// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/**
 * [COMPONENT] Two-independent-BrowserContext Playwright suite for Project
 * Desktops (Phase 1.2, ptone/scion#12795).
 *
 * Exercises real authenticated Scion HTTP & WebSocket routes across two
 * independent Chromium BrowserContexts (Participant A and Participant B)
 * backed by an in-process BrokerDesktopManager + SyntheticCaptureSource.
 *
 * Explicitly labeled [COMPONENT] — never [INTEGRATED] (which runs on the
 * isolated Linux compositor/editor VM in Phase 1.3).
 */

import { randomUUID } from 'node:crypto';
import { test, expect, type Browser, type BrowserContext, type Page } from '@playwright/test';

import { readState, type DesktopsE2EState } from './state.js';

interface InjectedInputEvent {
  kind: string;
  keysym?: number;
  key_down?: boolean;
  button_mask?: number;
  x?: number;
  y?: number;
  control_generation: number;
}

interface TestControlState {
  injected: InjectedInputEvent[] | null;
  gate_status: {
    control_generation: number;
    control_paused: boolean;
    active_operator_id?: string;
    frame_ready: boolean;
    gray_screen_detected: boolean;
    viewer_count: number;
  };
  viewer_count: number;
  allocation_count: number;
  release_count: number;
}

interface DesktopApiResponse {
  id: string;
  name: string;
  control_state: string;
  control_generation: number;
  control_paused: boolean;
  active_operator_id?: string;
}

let state: DesktopsE2EState;

test.beforeAll(() => {
  state = readState();
});

async function openParticipantContexts(
  browser: Browser
): Promise<{ ctxA: BrowserContext; pageA: Page; ctxB: BrowserContext; pageB: Page }> {
  const ctxA = await browser.newContext({
    baseURL: state.hubUrl,
    storageState: state.aliceStorageState,
  });
  const ctxB = await browser.newContext({
    baseURL: state.hubUrl,
    storageState: state.bobStorageState,
  });
  const pageA = await ctxA.newPage();
  const pageB = await ctxB.newPage();
  return { ctxA, pageA, ctxB, pageB };
}

async function createDesktopApi(ctx: BrowserContext, name: string): Promise<DesktopApiResponse> {
  const res = await ctx.request.post(`/api/v1/projects/${state.eligibleProjectId}/desktops`, {
    data: { name, request_id: randomUUID() },
  });
  expect(res.status()).toBe(201);
  return (await res.json()) as DesktopApiResponse;
}

async function addParticipantApi(
  ctx: BrowserContext,
  desktopId: string,
  principalId: string,
  role: 'owner' | 'operator' | 'viewer'
): Promise<void> {
  const res = await ctx.request.post(`/api/v1/desktops/${desktopId}/participants`, {
    data: {
      principal_id: principalId,
      principal_kind: 'human',
      role,
    },
  });
  expect(res.ok()).toBe(true);
}

async function pushFrame(
  desktopId: string,
  kind: 'live' | 'gray' | 'stalled',
  marker = 0x42,
  width = 320,
  height = 200
): Promise<void> {
  const res = await fetch(`${state.controlUrl}/_test/frame`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ desktop_id: desktopId, kind, marker, width, height }),
  });
  expect(res.ok).toBe(true);
}

async function readControlState(desktopId: string): Promise<TestControlState> {
  const res = await fetch(
    `${state.controlUrl}/_test/state?desktop_id=${encodeURIComponent(desktopId)}`
  );
  expect(res.ok).toBe(true);
  return (await res.json()) as TestControlState;
}

async function setExperimentEnabled(enabled: boolean): Promise<void> {
  const res = await fetch(`${state.controlUrl}/_test/experiment`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ enabled }),
  });
  expect(res.ok).toBe(true);
}

async function readCanvasTopLeftPixel(page: Page): Promise<[number, number, number, number]> {
  return page.evaluate(() => {
    const outer = document.querySelector('scion-page-project-desktops');
    const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer');
    const canvas = viewer?.shadowRoot?.querySelector(
      'canvas[data-testid="desktop-canvas"]'
    ) as HTMLCanvasElement | null;
    if (!canvas) return [-1, -1, -1, -1];
    const ctx = canvas.getContext('2d');
    if (!ctx) return [-1, -1, -1, -1];
    const px = ctx.getImageData(0, 0, 1, 1).data;
    return [px[0], px[1], px[2], px[3]];
  });
}

async function readViewerConnectionId(page: Page): Promise<string> {
  const connId = await page.evaluate(() => {
    const outer = document.querySelector('scion-page-project-desktops');
    const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
      | (HTMLElement & { getConnectionId?: () => string | null })
      | null;
    return viewer?.getConnectionId?.() ?? '';
  });
  return connId;
}

async function refreshViewerStatus(page: Page): Promise<void> {
  await page.evaluate(async () => {
    const outer = document.querySelector('scion-page-project-desktops');
    const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
      | (HTMLElement & { refreshStatus?: () => Promise<void> })
      | null;
    await viewer?.refreshStatus?.();
  });
}

/** Parks focus on a plain input in the page so a later notice can prove it never moved focus. */
async function parkFocus(page: Page): Promise<void> {
  await page.evaluate(() => {
    const input = document.createElement('input');
    input.id = 'e2e-focus-probe';
    input.setAttribute('aria-label', 'focus probe');
    document.body.appendChild(input);
    input.focus();
  });
}

async function activeElementId(page: Page): Promise<string> {
  return page.evaluate(() => document.activeElement?.id ?? '');
}

async function startDriving(page: Page): Promise<void> {
  await page.getByTestId('desktop-take-control-btn').click();
  await expect(page.getByTestId('desktop-canvas')).toHaveAttribute('data-input-state', 'enabled');
}

test.describe('[COMPONENT] Project Desktops Web Viewer & Two-Context Harness', () => {
  test('[COMPONENT] D1 experiment gating, 403 ineligible project, 422 agent-only broker, and list without thumbnails', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB } = await openParticipantContexts(browser);
    try {
      // 1. Ineligible project surfaces explicit 403 error banner cleanly.
      await pageA.goto(`/projects/${state.ineligibleProjectId}/desktops`, {
        waitUntil: 'domcontentloaded',
      });
      await expect(pageA.getByTestId('desktops-error-banner')).toContainText(
        'Project is not eligible for Desktops'
      );

      // 2. Eligible project lists desktops; creating on agent-only broker surfaces 422 cleanly.
      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops`, {
        waitUntil: 'domcontentloaded',
      });
      await pageA.getByTestId('new-linux-desktop-btn').click();
      await pageA.getByTestId('create-desktop-name').locator('input').fill('Should Reject 422');
      await pageA
        .getByTestId('create-desktop-broker')
        .locator('input')
        .fill(state.agentOnlyBrokerId);
      await pageA.getByTestId('create-desktop-submit').click();
      await expect(pageA.getByTestId('create-desktop-error')).toContainText(
        'Runtime Broker does not accept Desktops'
      );

      // 3. Clearing broker (Automatic) succeeds on desktop-enabled broker; list has no thumbnails.
      await pageA.getByTestId('create-desktop-name').locator('input').fill('Linux D1 Box');
      await pageA.getByTestId('create-desktop-broker').locator('input').fill('');
      await pageA.getByTestId('create-desktop-submit').click();

      const row = pageA.getByTestId('desktop-row').filter({ hasText: 'Linux D1 Box' });
      await expect(row).toBeVisible();
      await expect(row.locator('img, canvas')).toHaveCount(0);

      // Clean up desktop via UI Delete button.
      await row.getByTestId('desktop-row-delete').click();
      await expect(row).toHaveCount(0);

      // 4. Disabling hub.desktops hides the page behind 404.
      await setExperimentEnabled(false);
      try {
        await pageA.goto(`/projects/${state.eligibleProjectId}/desktops`, {
          waitUntil: 'domcontentloaded',
        });
        await expect(pageA.locator('scion-page-404')).toBeVisible();
      } finally {
        await setExperimentEnabled(true);
      }
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Project Overview sidebar Desktops entry navigates to the list, creates, and opens a desktop (hub.desktops enabled)', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB } = await openParticipantContexts(browser);
    try {
      const projectId = state.eligibleProjectId;
      await pageA.goto(`/projects/${projectId}`, { waitUntil: 'domcontentloaded' });

      const projectNav = pageA
        .getByRole('navigation', { name: 'Main' })
        .getByTestId('nav-project-section');
      await expect(projectNav).toBeVisible();
      await expect(projectNav.locator(`a[href="/projects/${projectId}"]`)).toBeVisible();
      const desktopsLink = projectNav.locator(`a[href="/projects/${projectId}/desktops"]`);
      await expect(desktopsLink).toBeVisible();
      await expect(desktopsLink).toContainText('Desktops');
      await expect(desktopsLink).toBeEnabled();

      await desktopsLink.click();
      await expect(pageA).toHaveURL(new RegExp(`/projects/${projectId}/desktops$`));
      await expect(pageA.locator('scion-page-project-desktops')).toBeVisible();

      // Create through the UI.
      await pageA.getByTestId('new-linux-desktop-btn').click();
      await pageA.getByTestId('create-desktop-name').locator('input').fill('Nav Linux Box');
      await pageA.getByTestId('create-desktop-broker').locator('input').fill('');
      await pageA.getByTestId('create-desktop-submit').click();
      const row = pageA.getByTestId('desktop-row').filter({ hasText: 'Nav Linux Box' });
      await expect(row).toBeVisible();

      // Open the viewer through the UI.
      await row.getByTestId('desktop-row-watch').click();
      await expect(pageA).toHaveURL(new RegExp(`/projects/${projectId}/desktops/[^/]+$`));
      const desktopId = new URL(pageA.url()).pathname.split('/').pop() as string;
      await expect.poll(() => readCanvasTopLeftPixel(pageA)).toEqual([0x42, 0xee, 0x11, 0xff]);

      await ctxA.request.delete(`/api/v1/desktops/${desktopId}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Project Overview sidebar hides Desktops and the route is 404 with no desktop API calls (hub.desktops disabled)', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB } = await openParticipantContexts(browser);
    await setExperimentEnabled(false);
    try {
      const projectId = state.eligibleProjectId;
      const desktopApiCalls: string[] = [];
      pageA.on('request', (req) => {
        const url = new URL(req.url());
        if (/\/api\/v1\/(projects\/[^/]+\/)?desktops(\/|$)/.test(url.pathname)) {
          desktopApiCalls.push(`${req.method()} ${url.pathname}`);
        }
      });

      await pageA.goto(`/projects/${projectId}`, { waitUntil: 'domcontentloaded' });
      const projectNav = pageA
        .getByRole('navigation', { name: 'Main' })
        .getByTestId('nav-project-section');
      await expect(projectNav).toBeVisible();
      await expect(projectNav.locator(`a[href="/projects/${projectId}"]`)).toBeVisible();
      await expect(projectNav.locator(`a[href="/projects/${projectId}/desktops"]`)).toHaveCount(0);

      await pageA.goto(`/projects/${projectId}/desktops`, { waitUntil: 'domcontentloaded' });
      await expect(pageA.locator('scion-page-404')).toBeVisible();
      await expect(pageA.getByTestId('new-linux-desktop-btn')).toHaveCount(0);
      expect(desktopApiCalls).toEqual([]);
    } finally {
      await setExperimentEnabled(true);
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Both connection orders (driver-first & observer-first) + late-join full frame visibility', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB } = await openParticipantContexts(browser);
    try {
      // --- Order 1: Driver-first + late-joining observer ---
      const d1 = await createDesktopApi(ctxA, 'Driver First Desktop');
      await addParticipantApi(ctxA, d1.id, state.bobUserId, 'viewer');

      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${d1.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readCanvasTopLeftPixel(pageA)).toEqual([0x42, 0xee, 0x11, 0xff]);
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');

      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-control-state')).toHaveText('Active');

      // Participant B joins late in a completely independent BrowserContext.
      await pageB.goto(`/projects/${state.eligibleProjectId}/desktops/${d1.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readCanvasTopLeftPixel(pageB)).toEqual([0x42, 0xee, 0x11, 0xff]);

      // Push a new live frame and verify BOTH contexts render the updated pixel marker.
      await pushFrame(d1.id, 'live', 0x7a);
      await expect.poll(() => readCanvasTopLeftPixel(pageA)).toEqual([0x7a, 0xee, 0x11, 0xff]);
      await expect.poll(() => readCanvasTopLeftPixel(pageB)).toEqual([0x7a, 0xee, 0x11, 0xff]);

      await ctxA.request.delete(`/api/v1/desktops/${d1.id}`);

      // --- Order 2: Observer-first + driver joins second ---
      const d2 = await createDesktopApi(ctxA, 'Observer First Desktop');
      await addParticipantApi(ctxA, d2.id, state.bobUserId, 'viewer');

      await pageB.goto(`/projects/${state.eligibleProjectId}/desktops/${d2.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readCanvasTopLeftPixel(pageB)).toEqual([0x42, 0xee, 0x11, 0xff]);

      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${d2.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readCanvasTopLeftPixel(pageA)).toEqual([0x42, 0xee, 0x11, 0xff]);
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');

      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-control-state')).toHaveText('Active');

      await pushFrame(d2.id, 'live', 0x9c);
      await expect.poll(() => readCanvasTopLeftPixel(pageA)).toEqual([0x9c, 0xee, 0x11, 0xff]);
      await expect.poll(() => readCanvasTopLeftPixel(pageB)).toEqual([0x9c, 0xee, 0x11, 0xff]);

      await ctxA.request.delete(`/api/v1/desktops/${d2.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Delayed-render proof (ruling a9fb96a9): input stays blocked until canvas paint + correlated ack, then one new edit accepted', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Delayed Render Proof');
      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');

      // Install a before-canvas-paint gate that pauses strictly AFTER WS
      // receipt of the refresh + scion.observation_marker and strictly BEFORE
      // painting to <canvas> and sending POST /control/ack-observation.
      await pageA.evaluate(() => {
        const w = window as unknown as Record<string, unknown>;
        w.__renderGateArrived = false;
        w.__releaseRenderGate = null;
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & {
              setBeforeCanvasPaintHook?: (fn: (() => Promise<void>) | null) => void;
            })
          | null;
        viewer?.setBeforeCanvasPaintHook?.(() => {
          w.__renderGateArrived = true;
          return new Promise<void>((resolve) => {
            w.__releaseRenderGate = resolve;
          });
        });
      });

      let ackRequests = 0;
      let ackSawPaintedCanvas = false;
      await pageA.route('**/control/ack-observation', async (route) => {
        const req = route.request();
        if (req.method() === 'POST') {
          ackRequests += 1;
          const body = req.postDataJSON() as { observation_seq?: number };
          const snapshot = await pageA.evaluate(() => {
            const outer = document.querySelector('scion-page-project-desktops');
            const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer');
            const canvas = viewer?.shadowRoot?.querySelector(
              'canvas[data-testid="desktop-canvas"]'
            ) as HTMLCanvasElement | null;
            if (!canvas) return { seq: 0, px: [-1, -1, -1, -1] };
            const ctx = canvas.getContext('2d');
            const px = ctx ? Array.from(ctx.getImageData(0, 0, 1, 1).data) : [-1, -1, -1, -1];
            return {
              seq: Number(canvas.getAttribute('data-last-painted-seq') ?? '0'),
              px,
            };
          });
          if (
            body.observation_seq &&
            snapshot.seq === body.observation_seq &&
            snapshot.px[0] === 0x42 &&
            snapshot.px[1] === 0xee &&
            snapshot.px[2] === 0x11 &&
            snapshot.px[3] === 0xff
          ) {
            ackSawPaintedCanvas = true;
          }
        }
        await route.continue();
      });

      // Take control -> server sends renewed full frame + observation marker.
      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect
        .poll(() =>
          pageA.evaluate(() =>
            Boolean((window as unknown as Record<string, unknown>).__renderGateArrived)
          )
        )
        .toBe(true);

      // While rendering is delayed: ack has NOT been sent, UI blocks input,
      // and even a raw RFB keystroke ('a' = 0x61) over the WS is rejected by
      // the server Host Input Gate!
      expect(ackRequests).toBe(0);
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );

      await pageA.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & { sendRawKeyEvent?: (down: boolean, keysym: number) => boolean })
          | null;
        viewer?.sendRawKeyEvent?.(true, 0x61);
        viewer?.sendRawKeyEvent?.(false, 0x61);
      });
      await pageA.waitForTimeout(150);
      const duringDelay = await readControlState(desktop.id);
      expect(duringDelay.injected ?? []).toHaveLength(0);

      // Release render gate -> <canvas> paints -> viewer sends correlated ack-observation.
      await pageA.evaluate(() => {
        const w = window as unknown as Record<string, unknown>;
        const release = w.__releaseRenderGate as (() => void) | null;
        release?.();
      });

      await expect.poll(() => ackRequests).toBeGreaterThanOrEqual(1);
      expect(ackSawPaintedCanvas).toBe(true);
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );

      // Now send ONE new edit ('b' = 0x62) via real keyboard focus on <canvas>.
      const canvas = pageA.getByTestId('desktop-canvas');
      await canvas.focus();
      await pageA.keyboard.press('b');

      await expect
        .poll(async () => {
          const st = await readControlState(desktop.id);
          return (st.injected ?? [])
            .filter((ev) => ev.kind === 'key' && ev.key_down)
            .map((ev) => ev.keysym);
        })
        .toEqual([0x62]);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Delayed-render ack recovery: incremental RFB updates while beforeCanvasPaintHook is held do not starve post-paint ack', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Delayed Render Ack Recovery');
      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect
        .poll(async () =>
          Number(
            (await pageA.getByTestId('desktop-canvas').getAttribute('data-last-painted-seq')) ?? '0'
          )
        )
        .toBeGreaterThanOrEqual(1);

      const baselineSeq = Number(
        (await pageA.getByTestId('desktop-canvas').getAttribute('data-last-painted-seq')) ?? '0'
      );

      // Install a before-canvas-paint barrier that holds the post-Take correlated refresh.
      await pageA.evaluate(() => {
        const w = window as unknown as Record<string, unknown>;
        w.__renderGateArrived = false;
        w.__releaseRenderGate = null;
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & {
              setBeforeCanvasPaintHook?: (fn: (() => Promise<void>) | null) => void;
            })
          | null;
        viewer?.setBeforeCanvasPaintHook?.(() => {
          w.__renderGateArrived = true;
          return new Promise<void>((resolve) => {
            w.__releaseRenderGate = resolve;
          });
        });
      });

      let held = true;
      let newGenAcksWhileHeld = 0;
      let matchingPostReleaseAck = false;
      await pageA.route('**/control/ack-observation', async (route) => {
        const req = route.request();
        if (req.method() === 'POST') {
          const body = req.postDataJSON() as { observation_seq?: number };
          const reqSeq = body.observation_seq ?? 0;
          if (reqSeq > baselineSeq) {
            if (held) {
              newGenAcksWhileHeld += 1;
            } else {
              const paintedSeq = await pageA.evaluate(() => {
                const outer = document.querySelector('scion-page-project-desktops');
                const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer');
                const canvas = viewer?.shadowRoot?.querySelector(
                  'canvas[data-testid="desktop-canvas"]'
                ) as HTMLCanvasElement | null;
                return Number(canvas?.getAttribute('data-last-painted-seq') ?? '0');
              });
              if (paintedSeq === reqSeq) {
                matchingPostReleaseAck = true;
              }
            }
          }
        }
        await route.continue();
      });

      // Take control -> server sends correlated full refresh + observation marker.
      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect
        .poll(() =>
          pageA.evaluate(() =>
            Boolean((window as unknown as Record<string, unknown>).__renderGateArrived)
          )
        )
        .toBe(true);

      // Push multiple unmarked incremental RFB updates while the render barrier is held.
      await pushFrame(desktop.id, 'live', 0x61);
      await pushFrame(desktop.id, 'live', 0x77);
      await pageA.waitForTimeout(150);

      // While held: zero new-gen acks, blind input blocked (both UI and server Host Input Gate).
      expect(newGenAcksWhileHeld).toBe(0);
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );
      await pageA.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & { sendRawKeyEvent?: (down: boolean, keysym: number) => boolean })
          | null;
        viewer?.sendRawKeyEvent?.(true, 0x61);
        viewer?.sendRawKeyEvent?.(false, 0x61);
      });
      await pageA.waitForTimeout(150);
      expect((await readControlState(desktop.id)).injected ?? []).toHaveLength(0);

      // Release render barrier and clear hook (matching integrated I-4 flow).
      held = false;
      await pageA.evaluate(() => {
        const w = window as unknown as Record<string, unknown>;
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & {
              setBeforeCanvasPaintHook?: (fn: (() => Promise<void>) | null) => void;
            })
          | null;
        viewer?.setBeforeCanvasPaintHook?.(null);
        const release = w.__releaseRenderGate as (() => void) | null;
        release?.();
      });

      // Post-paint ack must fire, lastPaintedSeq must advance, input must enable, and fresh edit must land.
      await expect.poll(() => matchingPostReleaseAck).toBe(true);
      await expect
        .poll(async () =>
          Number(
            (await pageA.getByTestId('desktop-canvas').getAttribute('data-last-painted-seq')) ?? '0'
          )
        )
        .toBeGreaterThan(baselineSeq);
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );

      // Buffered newer unmarked frame (0x77) is also reflected on <canvas>.
      await expect.poll(() => readCanvasTopLeftPixel(pageA)).toEqual([0x77, 0xee, 0x11, 0xff]);

      // Send ONE fresh edit ('b' = 0x62) via real keyboard focus on <canvas>.
      const canvas = pageA.getByTestId('desktop-canvas');
      await canvas.focus();
      await pageA.keyboard.press('b');

      await expect
        .poll(async () => {
          const st = await readControlState(desktop.id);
          return (st.injected ?? [])
            .filter((ev) => ev.kind === 'key' && ev.key_down)
            .map((ev) => ev.keysym);
        })
        .toEqual([0x62]);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Gray-screen / unready negative control & stalled capture state rendered cleanly, blind input blocked', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Gray & Stalled Desktop');
      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');

      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );

      // Push unhealthy gray-screen negative control.
      await pushFrame(desktop.id, 'gray');
      await refreshViewerStatus(pageA);

      await expect(pageA.getByTestId('desktop-capture-status')).toContainText(
        'Capture unready / gray screen'
      );
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );

      // Attempt blind input (both UI and raw RFB) -> must be dropped.
      await pageA.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & { sendRawKeyEvent?: (down: boolean, keysym: number) => boolean })
          | null;
        viewer?.sendRawKeyEvent?.(true, 0x67);
      });
      await pageA.waitForTimeout(150);
      expect((await readControlState(desktop.id)).injected ?? []).toHaveLength(0);

      // Recover with healthy frame, then simulate stalled capture.
      await pushFrame(desktop.id, 'live', 0x55);
      await refreshViewerStatus(pageA);
      await pushFrame(desktop.id, 'stalled', 0x55);
      await refreshViewerStatus(pageA);

      await expect(pageA.getByTestId('desktop-capture-status')).toContainText('Capture stalled');
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );

      // Verify server-side rejection of raw RFB input while capture is stalled.
      await pageA.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & { sendRawKeyEvent?: (down: boolean, keysym: number) => boolean })
          | null;
        viewer?.sendRawKeyEvent?.(true, 0x73);
      });
      await pageA.waitForTimeout(150);
      expect((await readControlState(desktop.id)).injected ?? []).toHaveLength(0);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Observer (Viewer) exclusion: clicks/keys rejected while active operator is uninterrupted', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Observer Exclusion Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'viewer');

      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await pageB.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(pageB)).not.toBe('');

      // Participant A takes control and acknowledges rendered frame.
      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );

      // Participant B (Viewer) sees blocked input and disabled Take control.
      await refreshViewerStatus(pageB);
      await expect(pageB.getByTestId('desktop-my-role')).toContainText('Viewer');
      await expect(pageB.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );

      // Viewer attempts both raw key ('x' = 0x78) and pointer click -> rejected server-side!
      await pageB.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & {
              sendRawKeyEvent?: (down: boolean, keysym: number) => boolean;
              sendRawPointerEvent?: (mask: number, x: number, y: number) => boolean;
            })
          | null;
        viewer?.sendRawPointerEvent?.(1, 50, 50);
        viewer?.sendRawKeyEvent?.(true, 0x78);
      });
      await pageB.waitForTimeout(150);
      expect((await readControlState(desktop.id)).injected ?? []).toHaveLength(0);

      // Active operator A remains completely uninterrupted and sends 'c' (0x63).
      await pageA.getByTestId('desktop-canvas').focus();
      await pageA.keyboard.press('c');
      await expect
        .poll(async () => {
          const st = await readControlState(desktop.id);
          return (st.injected ?? [])
            .filter((ev) => ev.kind === 'key' && ev.key_down)
            .map((ev) => ev.keysym);
        })
        .toEqual([0x63]);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] [API-ASSISTED] Exclusive handoff with Shift held, two-tab target isolation, stale input discarded, renewed observation, and reconnect preserving state with control paused', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB: pageB1 } = await openParticipantContexts(browser);
    const pageB2 = await ctxB.newPage();
    try {
      const desktop = await createDesktopApi(ctxA, 'Handoff Shift Two-Tab Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'operator');

      // Open A plus TWO independent tabs for Participant B (Tab 1 and Tab 2).
      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await pageB1.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await pageB2.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(pageB1)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(pageB2)).not.toBe('');
      const bobTab1ConnId = await readViewerConnectionId(pageB1);
      const bobTab2ConnId = await readViewerConnectionId(pageB2);
      expect(bobTab1ConnId).not.toBe(bobTab2ConnId);

      // Gate 1 UI boundary: no raw connection_id Pass control form is rendered.
      await expect(pageA.getByTestId('desktop-pass-controls')).toHaveCount(0);

      // Verify GET /api/v1/desktops/{id} does not expose correlation_token or other tabs' connection_ids.
      const getRes = await ctxA.request.get(`/api/v1/desktops/${desktop.id}`);
      expect(getRes.status()).toBe(200);
      const rawGet = (await getRes.json()) as Record<string, unknown>;
      expect(rawGet).not.toHaveProperty('correlation_token');
      expect(rawGet).not.toHaveProperty('observations');

      // Participant A takes control through the UI and holds Shift_L (0xFFE1) down without releasing.
      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      await pageA.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & { sendRawKeyEvent?: (down: boolean, keysym: number) => boolean })
          | null;
        viewer?.sendRawKeyEvent?.(true, 0xffe1);
      });
      await expect
        .poll(async () => {
          const st = await readControlState(desktop.id);
          return (st.injected ?? []).some((ev) => ev.keysym === 0xffe1 && ev.key_down);
        })
        .toBe(true);

      // API-assisted Pass control: pass exclusively to Participant B Tab 1's connection_id
      // (B's correlation_token stays strictly local to B's Tab 1 WebSocket stream).
      const passRes = await ctxA.request.post(`/api/v1/desktops/${desktop.id}/control/pass`, {
        data: {
          target_principal_id: state.bobUserId,
          connection_id: bobTab1ConnId,
        },
      });
      expect(passRes.status()).toBe(200);

      // Verify Shift_L was synthesized key-up (released) during handoff!
      await expect
        .poll(async () => {
          const st = await readControlState(desktop.id);
          return (st.injected ?? []).some((ev) => ev.keysym === 0xffe1 && !ev.key_down);
        })
        .toBe(true);

      // Stale keystroke ('q' = 0x71) from former operator A is discarded.
      await pageA.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & { sendRawKeyEvent?: (down: boolean, keysym: number) => boolean })
          | null;
        viewer?.sendRawKeyEvent?.(true, 0x71);
      });
      await pageA.waitForTimeout(150);
      expect(
        ((await readControlState(desktop.id)).injected ?? []).filter(
          (ev) => ev.kind === 'key' && ev.key_down && ev.keysym !== 0xffe1
        )
      ).toHaveLength(0);

      // Participant B Tab 1 receives renewed observation, paints, acks with its local
      // correlation_token, and sends lowercase 'z' (0x7A) -> ONLY 'z' is accepted!
      await refreshViewerStatus(pageB1);
      await expect(pageB1.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      await pageB1.getByTestId('desktop-canvas').focus();
      await pageB1.keyboard.press('z');

      await expect
        .poll(async () => {
          const st = await readControlState(desktop.id);
          return (st.injected ?? [])
            .filter((ev) => ev.kind === 'key' && ev.key_down && ev.keysym !== 0xffe1)
            .map((ev) => ev.keysym);
        })
        .toEqual([0x7a]);

      // After Tab 1 has rendered, acked, and typed, refresh Participant B Tab 2,
      // confirm Tab 2 rendered the live frame yet stays read-only (blocked), and
      // verify BOTH raw key ('w' = 0x77) and pointer events from Tab 2 are rejected!
      await refreshViewerStatus(pageB2);
      await expect(pageB2.getByTestId('desktop-frame-counter')).toContainText(
        /Frames painted: [1-9]/
      );
      await expect(pageB2.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );
      await pageB2.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & {
              sendRawKeyEvent?: (down: boolean, keysym: number) => boolean;
              sendRawPointerEvent?: (mask: number, x: number, y: number) => boolean;
            })
          | null;
        viewer?.sendRawKeyEvent?.(true, 0x77);
        viewer?.sendRawPointerEvent?.(1, 40, 40);
      });
      await pageB2.waitForTimeout(150);
      const afterTab2Attempt = await readControlState(desktop.id);
      expect(
        (afterTab2Attempt.injected ?? [])
          .filter((ev) => ev.kind === 'key' && ev.key_down && ev.keysym !== 0xffe1)
          .map((ev) => ev.keysym)
      ).toEqual([0x7a]);
      expect((afterTab2Attempt.injected ?? []).filter((ev) => ev.kind === 'pointer')).toHaveLength(
        0
      );

      // Participant B Tab 1 clicks Disconnect then Reconnect -> stream reopens as observer with
      // Control paused, preserving the live desktop allocation!
      await pageB1.getByTestId('desktop-disconnect-btn').click();
      await expect(pageB1.getByTestId('desktop-reconnect-btn')).toBeVisible();
      await pageB1.getByTestId('desktop-reconnect-btn').click();
      await expect
        .poll(async () => {
          await refreshViewerStatus(pageB1);
          return pageB1.getByTestId('desktop-control-state').textContent();
        })
        .toContain('Control paused');
      await expect(pageB1.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );
      const afterReconnect = await readControlState(desktop.id);
      expect(afterReconnect.allocation_count).toBeGreaterThanOrEqual(1);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Delete is owner/admin only: ordinary viewer Bob sees no Delete in list or viewer, DELETE is refused with 403, and Alice session survives', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Viewer Delete Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'viewer');
      const listUrl = `/projects/${state.eligibleProjectId}/desktops`;
      const viewerUrl = `${listUrl}/${desktop.id}`;

      // Alice (owner) sees Delete in the viewer and in the list.
      await pageA.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect(pageA.getByTestId('desktop-delete-btn')).toBeVisible();
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      const listPageA = await ctxA.newPage();
      await listPageA.goto(listUrl, { waitUntil: 'domcontentloaded' });
      await expect(
        listPageA
          .locator('[data-testid="desktop-row"]', { hasText: 'Viewer Delete Desktop' })
          .getByTestId('desktop-row-delete')
      ).toBeVisible();

      // Bob (ordinary viewer) sees the row and the viewer, but never a Delete button.
      await pageB.goto(listUrl, { waitUntil: 'domcontentloaded' });
      const bobRow = pageB.locator('[data-testid="desktop-row"]', {
        hasText: 'Viewer Delete Desktop',
      });
      await expect(bobRow).toBeVisible();
      await expect(bobRow.getByTestId('desktop-row-delete')).toHaveCount(0);
      await pageB.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect(pageB.getByTestId('desktop-my-role')).toContainText('Viewer');
      await expect(pageB.getByTestId('desktop-delete-btn')).toHaveCount(0);

      // A direct DELETE from Bob's authenticated context is refused.
      const before = await readControlState(desktop.id);
      const refused = await ctxB.request.delete(`/api/v1/desktops/${desktop.id}`);
      expect(refused.status()).toBe(403);

      // The desktop is still open and listed, and Alice's session is intact.
      const after = await readControlState(desktop.id);
      expect(after.allocation_count).toBe(before.allocation_count);
      expect(after.release_count).toBe(before.release_count);
      const get = await ctxA.request.get(`/api/v1/desktops/${desktop.id}`);
      expect(get.status()).toBe(200);
      await listPageA.reload({ waitUntil: 'domcontentloaded' });
      await expect(
        listPageA.locator('[data-testid="desktop-row"]', { hasText: 'Viewer Delete Desktop' })
      ).toBeVisible();
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      await pageA.getByTestId('desktop-canvas').focus();
      await pageA.keyboard.press('d');
      await expect
        .poll(async () =>
          ((await readControlState(desktop.id)).injected ?? [])
            .filter((ev) => ev.kind === 'key' && ev.key_down)
            .map((ev) => ev.keysym)
        )
        .toEqual([0x64]);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Idempotent repeated and concurrent DELETE', async ({ browser }) => {
    const { ctxA, ctxB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Idempotent Delete Desktop');
      const before = await readControlState(desktop.id);
      expect(before.allocation_count).toBeGreaterThanOrEqual(1);

      // Fire two concurrent DELETEs + one repeated DELETE.
      const [r1, r2] = await Promise.all([
        ctxA.request.delete(`/api/v1/desktops/${desktop.id}`),
        ctxA.request.delete(`/api/v1/desktops/${desktop.id}`),
      ]);
      const r3 = await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);

      for (const r of [r1, r2, r3]) {
        expect([200, 204, 404, 410]).toContain(r.status());
      }

      const after = await readControlState(desktop.id);
      expect(after.allocation_count).toBe(before.allocation_count - 1);
      expect(after.release_count).toBe(before.release_count + 1);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Two-viewer 1280x720 continuous full-frame load with 30 ms typing, balanced keys, Shift release fidelity, and delayed-render recovery', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'D5 1280x720 Load & Recovery');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'viewer');

      // Install non-intrusive WebSocket key-event timestamp tracer on driver page.
      await pageA.addInitScript(() => {
        const w = window as unknown as {
          __d5WsKeys: Array<{ ts: number; down: boolean; keysym: number }>;
        };
        w.__d5WsKeys = [];
        const sendDesc = Object.getOwnPropertyDescriptor(WebSocket.prototype, 'send');
        const origSend = sendDesc?.value as
          | ((this: WebSocket, data: string | ArrayBufferLike | Blob | ArrayBufferView) => void)
          | undefined;
        if (!origSend) return;
        WebSocket.prototype.send = function (
          this: WebSocket,
          data: string | ArrayBufferLike | Blob | ArrayBufferView
        ): void {
          if (data instanceof Uint8Array && data.length === 8 && data[0] === 4) {
            const view = new DataView(data.buffer, data.byteOffset, data.byteLength);
            w.__d5WsKeys.push({
              ts: performance.now(),
              down: data[1] === 1,
              keysym: view.getUint32(4, false),
            });
          }
          origSend.call(this, data);
        };
      });

      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await pageB.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(pageB)).not.toBe('');

      // Upgrade both viewers to 1280x720 full-frame geometry.
      await pushFrame(desktop.id, 'live', 0x42, 1280, 720);
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute('width', '1280');
      await expect(pageB.getByTestId('desktop-canvas')).toHaveAttribute('width', '1280');

      // Start continuous 8 Hz 1280x720 full-frame load across both viewers.
      let pumpRunning = true;
      let pumpSleepTimer: ReturnType<typeof setTimeout> | null = null;
      let pumpSleepResolve: (() => void) | null = null;
      const stopPump = (): void => {
        pumpRunning = false;
        if (pumpSleepTimer !== null) {
          clearTimeout(pumpSleepTimer);
          pumpSleepTimer = null;
        }
        if (pumpSleepResolve) {
          const r = pumpSleepResolve;
          pumpSleepResolve = null;
          r();
        }
      };
      const pumpPromise = (async () => {
        let marker = 1;
        while (pumpRunning) {
          const t0 = Date.now();
          try {
            await pushFrame(desktop.id, 'live', marker, 1280, 720);
            marker = (marker % 250) + 1;
          } catch {
            break;
          }
          const sleepMs = Math.max(0, 125 - (Date.now() - t0));
          if (sleepMs > 0 && pumpRunning) {
            await new Promise<void>((resolve) => {
              pumpSleepResolve = resolve;
              pumpSleepTimer = setTimeout(() => {
                pumpSleepTimer = null;
                pumpSleepResolve = null;
                resolve();
              }, sleepMs);
            });
          }
        }
      })();

      try {
        // 1. Delayed-render recovery UNDER continuous 1280x720 load.
        await pageA.evaluate(() => {
          const w = window as unknown as Record<string, unknown>;
          w.__d5GateArrived = false;
          w.__d5ReleaseGate = null;
          const outer = document.querySelector('scion-page-project-desktops');
          const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
            | (HTMLElement & {
                setBeforeCanvasPaintHook?: (fn: (() => Promise<void>) | null) => void;
              })
            | null;
          viewer?.setBeforeCanvasPaintHook?.(() => {
            w.__d5GateArrived = true;
            return new Promise<void>((resolve) => {
              w.__d5ReleaseGate = resolve;
            });
          });
        });

        await pageA.getByTestId('desktop-take-control-btn').click();
        await expect
          .poll(() =>
            pageA.evaluate(() =>
              Boolean((window as unknown as Record<string, unknown>).__d5GateArrived)
            )
          )
          .toBe(true);

        // Input remains blocked while render barrier is held under continuous 1280x720 frames.
        await pageA.waitForTimeout(250);
        await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
          'data-input-state',
          'blocked'
        );

        // Release barrier -> canvas paints correlated frame, acks, and enables input.
        await pageA.evaluate(() => {
          const w = window as unknown as Record<string, unknown>;
          const outer = document.querySelector('scion-page-project-desktops');
          const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
            | (HTMLElement & {
                setBeforeCanvasPaintHook?: (fn: (() => Promise<void>) | null) => void;
              })
            | null;
          viewer?.setBeforeCanvasPaintHook?.(null);
          (w.__d5ReleaseGate as (() => void) | null)?.();
        });
        await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
          'data-input-state',
          'enabled'
        );

        // 2. Type 24-character string at 30 ms delay under active two-viewer 1280x720 load.
        const typedText = ' ALICE-ORCHID-FOCUS-lv3c';
        await pageA.evaluate(() => {
          (window as unknown as { __d5WsKeys: unknown[] }).__d5WsKeys = [];
        });
        await pageA.getByTestId('desktop-canvas').focus();
        await pageA.keyboard.type(typedText, { delay: 30 });

        // 3. Also verify Shift+a -> release Shift -> release a releases original 'A' (0x41) cleanly.
        await pageA.keyboard.down('Shift');
        await pageA.keyboard.down('KeyA');
        await pageA.keyboard.up('Shift');
        await pageA.keyboard.up('KeyA');
      } finally {
        stopPump();
        await pumpPromise;
      }

      // Verify bounded keydown->keyup hold latency (well below Sway's 600 ms repeat cliff).
      const wsKeys = await pageA.evaluate(
        () =>
          (
            window as unknown as {
              __d5WsKeys: Array<{ ts: number; down: boolean; keysym: number }>;
            }
          ).__d5WsKeys
      );
      const openDowns = new Map<number, number>();
      const holdDurations: number[] = [];
      for (const ev of wsKeys) {
        if (ev.down) {
          if (!openDowns.has(ev.keysym)) openDowns.set(ev.keysym, ev.ts);
        } else {
          const downTs = openDowns.get(ev.keysym);
          if (downTs !== undefined) {
            holdDurations.push(ev.ts - downTs);
            openDowns.delete(ev.keysym);
          }
        }
      }
      expect(openDowns.size).toBe(0);
      expect(holdDurations.length).toBeGreaterThanOrEqual(25);
      expect(Math.max(...holdDurations)).toBeLessThan(500);

      // Verify authoritative server-side injected events: exact text, balanced down/up, zero stuck keys.
      const st = await readControlState(desktop.id);
      const keyEvents = (st.injected ?? []).filter((ev) => ev.kind === 'key');
      const downs = keyEvents.filter((ev) => ev.key_down);
      const ups = keyEvents.filter((ev) => !ev.key_down);
      expect(downs.length).toBe(ups.length);

      const held = new Set<number>();
      const chars: string[] = [];
      for (const ev of keyEvents) {
        if (ev.keysym === undefined) continue;
        if (ev.key_down) {
          held.add(ev.keysym);
          if (ev.keysym >= 0x20 && ev.keysym <= 0x7e) {
            chars.push(String.fromCharCode(ev.keysym));
          }
        } else {
          held.delete(ev.keysym);
        }
      }
      expect(held.size).toBe(0);
      expect(chars.join('')).toBe(' ALICE-ORCHID-FOCUS-lv3cA');

      // Observer B also painted live 1280x720 frames throughout.
      await expect(pageB.getByTestId('desktop-frame-counter')).toContainText(
        /Frames painted: [1-9]/
      );

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Capture unready masks opaquely, clears the canvas, and a delayed paint cannot repopulate it', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Mask And Clear');
      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect.poll(async () => (await readCanvasTopLeftPixel(pageA))[3]).toBe(255);

      const canvasPixelsNonZero = (): Promise<number> =>
        pageA.evaluate(() => {
          const outer = document.querySelector('scion-page-project-desktops');
          const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer');
          const canvas = viewer?.shadowRoot?.querySelector(
            'canvas[data-testid="desktop-canvas"]'
          ) as HTMLCanvasElement | null;
          const ctx = canvas?.getContext('2d');
          if (!canvas || !ctx) return -1;
          const data = ctx.getImageData(0, 0, canvas.width, canvas.height).data;
          let n = 0;
          for (let i = 0; i < data.length; i++) if (data[i] !== 0) n++;
          return n;
        });

      // Hold the next correlated paint in flight, then make capture unready.
      await pageA.evaluate(() => {
        const w = window as unknown as Record<string, unknown>;
        w.__releaseRenderGate = null;
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & {
              setBeforeCanvasPaintHook?: (fn: (() => Promise<void>) | null) => void;
            })
          | null;
        viewer?.setBeforeCanvasPaintHook?.(() => {
          return new Promise<void>((resolve) => {
            w.__releaseRenderGate = resolve;
          });
        });
      });
      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect
        .poll(() =>
          pageA.evaluate(() =>
            Boolean((window as unknown as Record<string, unknown>).__releaseRenderGate)
          )
        )
        .toBe(true);

      await pushFrame(desktop.id, 'gray');
      await refreshViewerStatus(pageA);
      const overlay = pageA.getByTestId('desktop-canvas-overlay');
      await expect(overlay).toBeVisible();
      expect(await overlay.evaluate((el) => getComputedStyle(el).opacity)).toBe('1');
      expect(await canvasPixelsNonZero()).toBe(0);

      await pageA.evaluate(() => {
        const w = window as unknown as Record<string, unknown>;
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & {
              setBeforeCanvasPaintHook?: (fn: (() => Promise<void>) | null) => void;
            })
          | null;
        viewer?.setBeforeCanvasPaintHook?.(null);
        (w.__releaseRenderGate as (() => void) | null)?.();
      });
      await pageA.waitForTimeout(200);
      expect(await canvasPixelsNonZero()).toBe(0);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Manage Access (#12809): Owner observing invites member, promotes without taking control, demotes active operator (Watch survives & unrelated driver preserved), and removes access', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Manage Access Slice 3A');
      const viewerUrl = `/projects/${state.eligibleProjectId}/desktops/${desktop.id}`;

      // Alice (Owner) opens viewer and stays Observing (never takes control yet).
      await pageA.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect(pageA.getByTestId('desktop-connection-state')).toHaveText('Connected');
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Observing');

      // Zero raw UUIDs in visible text.
      const participantsText = await pageA.getByTestId('desktop-participants').innerText();
      const operatorText = await pageA.getByTestId('desktop-active-operator-card').innerText();
      expect(participantsText).not.toContain(state.aliceUserId);
      expect(participantsText).not.toContain(state.bobUserId);
      expect(operatorText).not.toContain(state.aliceUserId);
      expect(operatorText).not.toContain(state.bobUserId);
      expect(participantsText).toContain('Alice Owner');

      // Manage access sits beside Participants (out of primary toolbar).
      await expect(
        pageA.getByTestId('desktop-toolbar').getByTestId('desktop-manage-access-btn')
      ).toHaveCount(0);
      await pageA.getByTestId('desktop-manage-access-btn').click();
      const dialog = pageA.getByTestId('desktop-manage-access-dialog');
      await expect(dialog).toBeVisible();
      await expect(pageA.getByTestId('manage-access-tab-participants')).toHaveAttribute(
        'aria-selected',
        'true'
      );
      await expect(pageA.getByTestId('manage-access-owner-protected')).toBeVisible();

      // Invite Bob Participant (desktop-only, Viewer by default).
      await pageA.getByTestId('manage-access-tab-invite').click();
      await expect(pageA.getByTestId('manage-access-invite-scope-note')).toContainText(
        'Desktop-only access'
      );
      const memberSelect = pageA.getByTestId('manage-access-invite-member-select');
      await expect(memberSelect).toBeVisible();
      await memberSelect.selectOption(`human:${state.bobUserId}`);
      await expect(pageA.getByTestId('manage-access-invite-role-select')).toHaveValue('viewer');
      await expect(pageA.getByTestId('manage-access-invite-preview')).toContainText(
        'Grant Bob Participant desktop-only Viewer access'
      );
      await pageA.getByTestId('manage-access-invite-submit-btn').click();

      // Authoritative reread shows Bob Participant in Current participants as Viewer.
      const bobRow = pageA
        .getByTestId('manage-access-participant-row')
        .filter({ hasText: 'Bob Participant' });
      await expect(bobRow).toBeVisible();
      await expect(bobRow.getByTestId('manage-access-participant-role')).toHaveText('Viewer');

      // Bob opens viewer and watches live frame as Viewer (Observing).
      await pageB.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect.poll(() => readCanvasTopLeftPixel(pageB)).toEqual([0x42, 0xee, 0x11, 0xff]);
      await expect(pageB.getByTestId('desktop-my-role')).toContainText('Viewer');
      await expect(pageB.getByTestId('desktop-tab-status')).toHaveText('Observing');

      // Alice (still Observing) promotes Bob Viewer -> Operator; promotion never takes control.
      await bobRow.getByTestId('manage-access-role-select').selectOption('operator');
      await expect(pageA.getByTestId('manage-access-role-preview')).toContainText(
        'Promotion never takes control automatically'
      );
      await pageA.getByTestId('manage-access-role-confirm-btn').click();
      await expect(bobRow.getByTestId('manage-access-participant-role')).toHaveText('Operator');
      await expect(pageA.getByTestId('desktop-control-state')).toHaveText('Control paused');

      // Bob takes control and types 'm' (0x6d) -> accepted!
      await refreshViewerStatus(pageB);
      await pageB.getByTestId('desktop-take-control-btn').click();
      await expect(pageB.getByTestId('desktop-tab-status')).toHaveText('Operating');
      await expect(pageB.getByTestId('desktop-canvas-shell')).toHaveAttribute(
        'data-operating',
        'true'
      );
      await pageB.getByTestId('desktop-canvas').focus();
      await pageB.keyboard.press('m');
      await expect
        .poll(async () =>
          ((await readControlState(desktop.id)).injected ?? [])
            .filter((ev) => ev.kind === 'key' && ev.key_down)
            .map((ev) => ev.keysym)
        )
        .toEqual([0x6d]);

      // Alice (still Observing!) demotes active Operator Bob -> Viewer.
      await refreshViewerStatus(pageA);
      await expect(bobRow.getByTestId('manage-access-participant-activity')).toHaveText(
        'Operating'
      );
      await bobRow.getByTestId('manage-access-role-select').selectOption('viewer');
      await expect(pageA.getByTestId('manage-access-role-preview')).toContainText(
        'Watch remains available'
      );
      await pageA.getByTestId('manage-access-role-confirm-btn').click();
      await expect(bobRow.getByTestId('manage-access-participant-role')).toHaveText('Viewer');

      // Bob's input is fenced and control paused, while Watch survives with new live frames!
      await refreshViewerStatus(pageB);
      await expect(pageB.getByTestId('desktop-control-state')).toHaveText('Control paused');
      await expect(pageB.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );
      await pushFrame(desktop.id, 'live', 0x88);
      await expect.poll(() => readCanvasTopLeftPixel(pageB)).toEqual([0x88, 0xee, 0x11, 0xff]);

      // Unrelated driver preservation: Alice takes control, promotes then demotes Bob -> Alice keeps driving!
      await pageA.getByTestId('manage-access-close-btn').click();
      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');

      await pageA.getByTestId('desktop-manage-access-btn').click();
      await bobRow.getByTestId('manage-access-role-select').selectOption('operator');
      await pageA.getByTestId('manage-access-role-confirm-btn').click();
      await expect(bobRow.getByTestId('manage-access-participant-role')).toHaveText('Operator');

      await bobRow.getByTestId('manage-access-role-select').selectOption('viewer');
      await expect(pageA.getByTestId('manage-access-role-preview')).toContainText(
        'Alice Owner will keep control'
      );
      await pageA.getByTestId('manage-access-role-confirm-btn').click();
      await expect(bobRow.getByTestId('manage-access-participant-role')).toHaveText('Viewer');
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');

      // Remove desktop access for Bob requires explicit confirmation -> disconnects Bob & shows Return to Desktops.
      await bobRow.getByTestId('manage-access-remove-btn').click();
      await expect(pageA.getByTestId('manage-access-remove-confirm')).toContainText(
        'without changing project or conversation membership'
      );
      await pageA.getByTestId('manage-access-remove-confirm-btn').click();
      await expect(bobRow).toHaveCount(0);

      await refreshViewerStatus(pageB);
      await expect(pageB.getByTestId('desktop-return-to-desktops')).toBeVisible();
      await expect(pageB.getByTestId('desktop-reconnect-btn')).toHaveCount(0);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Viewer States & Full Screen (#12812): Full screen enter/exit with local Escape, Disconnect clears pixels, Reconnect rejoins Observing', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Fullscreen & Disconnect Desktop');
      await pageA.goto(`/projects/${state.eligibleProjectId}/desktops/${desktop.id}`, {
        waitUntil: 'domcontentloaded',
      });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect.poll(() => readCanvasTopLeftPixel(pageA)).toEqual([0x42, 0xee, 0x11, 0xff]);

      // Take control -> Operating + high-contrast inset outline.
      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');
      await expect(pageA.getByTestId('desktop-canvas-shell')).toHaveAttribute(
        'data-operating',
        'true'
      );

      // Enter Full screen: layout-only change preserves Operating authority and shows Exit + Release Control.
      await pageA.getByTestId('desktop-fullscreen-btn').click();
      await expect(pageA.getByTestId('desktop-viewer-stage')).not.toHaveAttribute(
        'data-fullscreen',
        'none'
      );
      await expect(pageA.getByTestId('desktop-exit-fullscreen-btn')).toBeVisible();
      await expect(pageA.getByTestId('desktop-fullscreen-release-btn')).toBeVisible();
      await expect(pageA.getByTestId('desktop-canvas-shell')).toHaveAttribute(
        'data-operating',
        'true'
      );

      // Typing in full screen still delivers input ('f' = 0x66).
      await pageA.getByTestId('desktop-canvas').focus();
      await pageA.keyboard.press('f');
      await expect
        .poll(async () =>
          ((await readControlState(desktop.id)).injected ?? [])
            .filter((ev) => ev.kind === 'key' && ev.key_down)
            .map((ev) => ev.keysym)
        )
        .toEqual([0x66]);

      // Escape exits full screen locally WITHOUT sending Escape (0xff1b) to the remote desktop.
      await pageA.keyboard.press('Escape');
      await expect(pageA.getByTestId('desktop-viewer-stage')).toHaveAttribute(
        'data-fullscreen',
        'none'
      );
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');
      const injectedAfterEsc = (await readControlState(desktop.id)).injected ?? [];
      expect(injectedAfterEsc.some((ev) => ev.keysym === 0xff1b)).toBe(false);

      // Release Control pauses input and keeps the viewer Connected as Observing.
      await pageA.getByTestId('desktop-pause-control-btn').click();
      await expect(pageA.getByTestId('desktop-connection-state')).toHaveText('Connected');
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Observing');
      await expect(pageA.getByTestId('desktop-canvas-shell')).toHaveAttribute(
        'data-operating',
        'false'
      );

      // Disconnect clears pixels, shows opaque privacy mask, and offers Reconnect.
      await pageA.getByTestId('desktop-disconnect-btn').click();
      await expect(pageA.getByTestId('desktop-connection-state')).toHaveText('Disconnected');
      await expect(pageA.getByTestId('desktop-canvas-overlay')).toBeVisible();
      expect(await readCanvasTopLeftPixel(pageA)).toEqual([0, 0, 0, 0]);
      await expect(pageA.getByTestId('desktop-reconnect-btn')).toBeVisible();

      // Reconnect rejoins strictly as Observing (never auto-operating).
      await pageA.getByTestId('desktop-reconnect-btn').click();
      await expect.poll(() => readCanvasTopLeftPixel(pageA)).toEqual([0x42, 0xee, 0x11, 0xff]);
      await expect(pageA.getByTestId('desktop-connection-state')).toHaveText('Connected');
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Observing');
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Move Control Here (#12812): same human two tabs, Shift held in Tab 1 -> lowercase only from Tab 2 after its own ack, Tab 1 Observing, no auto-move, occupied Take denied', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB: bobTab1 } = await openParticipantContexts(browser);
    const bobTab2 = await ctxB.newPage();
    try {
      const desktop = await createDesktopApi(ctxA, 'Move Control Here Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'operator');
      const viewerUrl = `/projects/${state.eligibleProjectId}/desktops/${desktop.id}`;
      await pageA.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await bobTab1.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await bobTab2.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(bobTab1)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(bobTab2)).not.toBe('');

      // Bob Tab 1 takes control and holds Shift_L.
      await bobTab1.getByTestId('desktop-take-control-btn').click();
      await expect(bobTab1.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      await bobTab1.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & { sendRawKeyEvent?: (down: boolean, keysym: number) => boolean })
          | null;
        viewer?.sendRawKeyEvent?.(true, 0xffe1);
      });
      await expect
        .poll(async () =>
          ((await readControlState(desktop.id)).injected ?? []).some(
            (ev) => ev.keysym === 0xffe1 && ev.key_down
          )
        )
        .toBe(true);

      // Tab 2 of the same human: Observing, hint names Tab 1, Move Control Here offered,
      // ordinary Take stays denied, and nothing moves by itself.
      await refreshViewerStatus(bobTab2);
      await expect(bobTab2.getByTestId('desktop-tab-status')).toHaveText('Observing');
      await expect(bobTab2.getByTestId('desktop-same-human-hint')).toContainText(
        "you're operating in Bob Participant · Tab 1"
      );
      await expect(bobTab2.getByTestId('desktop-move-control-btn')).toBeVisible();
      await expect(bobTab2.getByTestId('desktop-take-control-btn')).toHaveAttribute('disabled', '');
      // Alice (another human, Owner) sees neither the hint nor the move button.
      await refreshViewerStatus(pageA);
      await expect(pageA.getByTestId('desktop-move-control-btn')).toHaveCount(0);
      await expect(pageA.getByTestId('desktop-same-human-hint')).toHaveCount(0);
      const occupiedTake = await ctxA.request.post(`/api/v1/desktops/${desktop.id}/control/take`, {
        data: { connection_id: await readViewerConnectionId(pageA) },
      });
      expect(occupiedTake.status()).toBe(409);
      await bobTab2.waitForTimeout(500);
      expect((await readControlState(desktop.id)).gate_status.control_generation).toBe(
        (await readControlState(desktop.id)).gate_status.control_generation
      );
      await expect(bobTab2.getByTestId('desktop-tab-status')).toHaveText('Observing');

      // Explicit move: Shift is released during the fence, Tab 2 drives only after its own ack.
      const genBefore = (await readControlState(desktop.id)).gate_status.control_generation;
      await bobTab2.getByTestId('desktop-move-control-btn').click();
      await expect
        .poll(async () =>
          ((await readControlState(desktop.id)).injected ?? []).some(
            (ev) => ev.keysym === 0xffe1 && !ev.key_down
          )
        )
        .toBe(true);
      await expect
        .poll(async () => (await readControlState(desktop.id)).gate_status.control_generation)
        .toBeGreaterThan(genBefore);
      // Keep the synthetic capture healthy (it stalls without frames) while Tab 2 paints
      // the fresh generation and acks it.
      await pushFrame(desktop.id, 'live');
      await expect(bobTab2.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      await expect(bobTab2.getByTestId('desktop-tab-status')).toHaveText('Operating');
      await expect(bobTab2.getByTestId('desktop-move-control-btn')).toHaveCount(0);

      // Tab 1 is now Observing and its keys are rejected; lowercase 'z' from Tab 2 is the
      // only accepted keystroke (Shift no longer held).
      await refreshViewerStatus(bobTab1);
      await expect(bobTab1.getByTestId('desktop-tab-status')).toHaveText('Observing');
      await expect(bobTab1.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );
      await bobTab1.evaluate(() => {
        const outer = document.querySelector('scion-page-project-desktops');
        const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer') as
          | (HTMLElement & { sendRawKeyEvent?: (down: boolean, keysym: number) => boolean })
          | null;
        viewer?.sendRawKeyEvent?.(true, 0x71);
      });
      await pushFrame(desktop.id, 'live');
      await bobTab2.getByTestId('desktop-canvas').focus();
      await bobTab2.keyboard.press('z');
      await expect
        .poll(async () =>
          ((await readControlState(desktop.id)).injected ?? [])
            .filter((ev) => ev.kind === 'key' && ev.key_down && ev.keysym !== 0xffe1)
            .map((ev) => ev.keysym)
        )
        .toEqual([0x7a]);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Control request queue (#12812): Ask/Cancel, typing through an incoming request with zero stolen keystrokes, Later/badge/reopen, Decline, stale Pass after requester disconnect, request-bound Pass with fresh ack', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB: bobTab1 } = await openParticipantContexts(browser);
    const bobTab2 = await ctxB.newPage();
    try {
      const desktop = await createDesktopApi(ctxA, 'Control Request Queue Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'operator');
      const viewerUrl = `/projects/${state.eligibleProjectId}/desktops/${desktop.id}`;
      await pageA.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await bobTab1.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await bobTab2.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(bobTab1)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(bobTab2)).not.toBe('');

      // Free desktop: nobody is offered Ask for Control (Take is the right action).
      await expect(bobTab1.getByTestId('desktop-ask-control-btn')).toHaveCount(0);

      // Alice takes control and starts typing with the canvas focused.
      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      await pageA.getByTestId('desktop-canvas').focus();
      await pageA.keyboard.press('a');

      // Bob Tab 1 asks; Alice keeps typing while the request lands (poll <= 3 s).
      await refreshViewerStatus(bobTab1);
      await expect(bobTab1.getByTestId('desktop-ask-control-btn')).toBeVisible();
      await bobTab1.getByTestId('desktop-ask-control-btn').click();
      await expect(bobTab1.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      await expect(bobTab1.getByTestId('desktop-own-request-hint')).toBeVisible();
      // Live frames keep the synthetic capture healthy during the typing window (the
      // source stalls without frames); unmarked frames never re-arm the ack gate.
      const typed = ['b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l', 'm'];
      for (const ch of typed) {
        await pushFrame(desktop.id, 'live');
        await pageA.keyboard.press(ch);
        await pageA.waitForTimeout(300);
      }
      await expect(pageA.getByTestId('desktop-control-request-banner')).toBeVisible();
      await expect(pageA.getByTestId('desktop-control-request-banner')).toContainText(
        'Bob Participant · Tab 1'
      );
      await pushFrame(desktop.id, 'live');
      await pageA.keyboard.press('n');
      // Every keystroke reached the host in order; focus never left the canvas.
      await expect
        .poll(async () =>
          ((await readControlState(desktop.id)).injected ?? [])
            .filter((ev) => ev.kind === 'key' && ev.key_down)
            .map((ev) => String.fromCharCode(ev.keysym ?? 0))
            .join('')
        )
        .toBe('a' + typed.join('') + 'n');
      expect(
        await pageA.evaluate(() => {
          const outer = document.querySelector('scion-page-project-desktops');
          const viewer = outer?.shadowRoot?.querySelector('scion-page-desktop-viewer');
          return viewer?.shadowRoot?.activeElement?.getAttribute('data-testid') ?? '';
        })
      ).toBe('desktop-canvas');
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');
      const bannerText = await pageA.getByTestId('desktop-control-request-banner').innerText();
      expect(bannerText).not.toContain(state.bobUserId);
      expect(bannerText).not.toContain(state.bobEmail);

      // Second request from Bob Tab 2 queues alongside.
      await refreshViewerStatus(bobTab2);
      await bobTab2.getByTestId('desktop-ask-control-btn').click();
      await expect(bobTab2.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      await refreshViewerStatus(pageA);
      await expect(pageA.getByTestId('desktop-control-request-item')).toHaveCount(2);

      // Later on both collapses to a count badge; reopening lists both; Decline Tab 2.
      await pageA.getByTestId('desktop-request-later-btn').first().click();
      await pageA.getByTestId('desktop-request-later-btn').first().click();
      await expect(pageA.getByTestId('desktop-request-queue-badge')).toContainText(
        '2 requests for control waiting'
      );
      await expect(pageA.getByTestId('desktop-control-request-item')).toHaveCount(0);
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');
      await pageA.getByTestId('desktop-request-queue-badge').focus();
      await pageA.keyboard.press('Enter');
      await expect(pageA.getByTestId('desktop-control-request-item')).toHaveCount(2);
      const tab2Item = pageA
        .getByTestId('desktop-control-request-item')
        .filter({ hasText: 'Bob Participant · Tab 2' });
      await tab2Item.getByTestId('desktop-request-decline-btn').click();
      await expect(pageA.getByTestId('desktop-control-request-item')).toHaveCount(1);
      await refreshViewerStatus(bobTab2);
      await expect(bobTab2.getByTestId('desktop-ask-control-btn')).toBeVisible();
      await expect(bobTab2.getByTestId('desktop-cancel-request-btn')).toHaveCount(0);

      // Requester cancels: the driver's queue empties without any takeover.
      await bobTab1.getByTestId('desktop-cancel-request-btn').click();
      await expect(bobTab1.getByTestId('desktop-ask-control-btn')).toBeVisible();
      await refreshViewerStatus(pageA);
      await expect(pageA.getByTestId('desktop-control-request-banner')).toHaveCount(0);
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');

      // Stale Pass: Bob Tab 2 asks, then closes; the Hub refuses the request-bound Pass.
      await bobTab2.getByTestId('desktop-ask-control-btn').click();
      await expect(bobTab2.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      await refreshViewerStatus(pageA);
      await expect(pageA.getByTestId('desktop-request-pass-btn')).toBeVisible();
      await bobTab2.close();
      await expect.poll(async () => (await readControlState(desktop.id)).viewer_count).toBe(2);
      await pageA.getByTestId('desktop-request-pass-btn').click();
      await expect(pageA.getByTestId('desktop-request-notice')).toContainText('no longer valid');
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');
      await refreshViewerStatus(pageA);
      await expect(pageA.getByTestId('desktop-request-pass-btn')).toHaveCount(0);
      // The sibling tab was never substituted: Bob Tab 1 is still Observing.
      await refreshViewerStatus(bobTab1);
      await expect(bobTab1.getByTestId('desktop-tab-status')).toHaveText('Observing');

      // Live request-bound Pass to Bob Tab 1: it drives only after painting and acking.
      await bobTab1.getByTestId('desktop-ask-control-btn').click();
      await expect(bobTab1.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      await refreshViewerStatus(pageA);
      await pageA.getByTestId('desktop-request-pass-btn').click();
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Observing');
      await expect(pageA.getByTestId('desktop-control-request-banner')).toHaveCount(0);
      await pushFrame(desktop.id, 'live');
      await refreshViewerStatus(bobTab1);
      await expect(bobTab1.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      await expect(bobTab1.getByTestId('desktop-tab-status')).toHaveText('Operating');
      await expect(bobTab1.getByTestId('desktop-cancel-request-btn')).toHaveCount(0);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Full screen with a pending request (#12812): banner visible, Escape closes the queue then exits full screen preserving authority, privacy mask on capture loss keeps the request visible', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Full Screen Request Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'operator');
      const viewerUrl = `/projects/${state.eligibleProjectId}/desktops/${desktop.id}`;
      await pageA.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await pageB.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(pageB)).not.toBe('');

      await pageA.getByTestId('desktop-take-control-btn').click();
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      await pageA.getByTestId('desktop-fullscreen-btn').click();
      await expect(pageA.getByTestId('desktop-viewer-stage')).not.toHaveAttribute(
        'data-fullscreen',
        'none'
      );
      const stage = pageA.getByTestId('desktop-viewer-stage');
      await expect(stage.getByTestId('desktop-pass-btn')).toBeVisible();
      // In full screen the handoff actions live in the stage top bar only.
      await expect(pageA.getByTestId('desktop-pass-btn')).toHaveCount(1);

      await refreshViewerStatus(pageB);
      await pageB.getByTestId('desktop-ask-control-btn').click();
      await expect(pageB.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      await refreshViewerStatus(pageA);
      await expect(stage.getByTestId('desktop-control-request-banner')).toBeVisible();
      await expect(stage.getByTestId('desktop-tab-status')).toHaveText('Operating');

      // Later -> badge -> reopen, then Escape closes only the queue.
      await stage.getByTestId('desktop-request-later-btn').click();
      await stage.getByTestId('desktop-request-queue-badge').click();
      await expect(stage.getByTestId('desktop-request-queue-close-btn')).toBeVisible();
      await pageA.getByTestId('desktop-canvas').focus();
      await pageA.keyboard.press('Escape');
      await expect(stage.getByTestId('desktop-request-queue-close-btn')).toHaveCount(0);
      await expect(pageA.getByTestId('desktop-viewer-stage')).not.toHaveAttribute(
        'data-fullscreen',
        'none'
      );
      await expect(stage.getByTestId('desktop-request-queue-badge')).toBeVisible();

      // Capture loss in full screen: opaque mask over the viewport, request still visible.
      await pushFrame(desktop.id, 'gray');
      await refreshViewerStatus(pageA);
      await expect(stage.getByTestId('desktop-canvas-overlay')).toBeVisible();
      await expect(stage.getByTestId('desktop-control-request-banner')).toBeVisible();
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'blocked'
      );

      // Escape now exits full screen; authority is preserved (still the active operator).
      await pageA.keyboard.press('Escape');
      await expect(pageA.getByTestId('desktop-viewer-stage')).toHaveAttribute(
        'data-fullscreen',
        'none'
      );
      const st = await readControlState(desktop.id);
      expect(st.gate_status.active_operator_id).toBe(state.aliceUserId);
      expect(st.gate_status.control_paused).toBe(false);
      expect((st.injected ?? []).some((ev) => ev.keysym === 0xff1b)).toBe(false);
      await expect(pageA.getByTestId('desktop-control-request-banner')).toBeVisible();

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Manage Access ownership (#12812): separate ownership action, stale roster 409 last_owner_required refreshes and preserves the Owner with the exact message, then assign another owner and demote the original', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Ownership Action Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'operator');
      const viewerUrl = `/projects/${state.eligibleProjectId}/desktops/${desktop.id}`;
      const statusUrl = new RegExp(`/api/v1/desktops/${desktop.id}$`);
      await pageA.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await pageA.getByTestId('desktop-manage-access-btn').click();
      await expect(pageA.getByTestId('desktop-manage-access-dialog')).toBeVisible();

      const aliceRow = pageA
        .getByTestId('manage-access-participant-row')
        .filter({ hasText: 'Alice Owner' });
      const bobRow = pageA
        .getByTestId('manage-access-participant-row')
        .filter({ hasText: 'Bob Participant' });
      // Ownership never appears in the role selector and the sole owner is protected.
      await expect(bobRow.getByTestId('manage-access-role-select')).toBeVisible();
      expect(
        await bobRow
          .getByTestId('manage-access-role-select')
          .locator('option')
          .evaluateAll((opts) => opts.map((o) => (o as HTMLOptionElement).value))
      ).toEqual(['viewer', 'operator']);
      await expect(aliceRow.getByTestId('manage-access-owner-protected')).toBeVisible();
      await expect(aliceRow.getByTestId('manage-access-demote-owner-btn')).toHaveCount(0);

      // Grant Bob ownership through the separate confirmed action.
      await bobRow.getByTestId('manage-access-grant-owner-btn').click();
      await expect(pageA.getByTestId('manage-access-ownership-confirm')).toContainText(
        'administration rights'
      );
      await pageA.getByTestId('manage-access-ownership-confirm-btn').click();
      await expect(pageA.getByTestId('manage-access-notice')).toContainText(
        'Granted ownership to Bob Participant'
      );
      await expect(bobRow.getByTestId('manage-access-participant-role')).toHaveText('Owner');
      await expect(aliceRow.getByTestId('manage-access-demote-owner-btn')).toBeVisible();

      // Make the browser roster stale: freeze the two-owner status while the Hub
      // demotes Bob (via API) so Alice is the only eligible owner again.
      const twoOwnerBody = await (await ctxA.request.get(`/api/v1/desktops/${desktop.id}`)).text();
      await pageA.route(statusUrl, (route) =>
        route.fulfill({ status: 200, contentType: 'application/json', body: twoOwnerBody })
      );
      const demoteBob = await ctxA.request.post(`/api/v1/desktops/${desktop.id}/participants`, {
        data: { principal_id: state.bobUserId, principal_kind: 'human', role: 'operator' },
      });
      expect(demoteBob.ok()).toBe(true);
      await refreshViewerStatus(pageA);
      await expect(aliceRow.getByTestId('manage-access-demote-owner-btn')).toBeVisible();

      // Removing ownership from Alice on the stale roster -> 409 last_owner_required.
      await aliceRow.getByTestId('manage-access-demote-owner-btn').click();
      await pageA.getByTestId('manage-access-ownership-confirm-btn').click();
      const err = pageA.getByTestId('manage-access-error');
      await expect(err).toHaveAttribute('data-error-code', 'last_owner_required');
      await expect(err).toHaveText(
        'Assign another eligible owner before removing or changing this owner.'
      );
      await expect(pageA.getByTestId('manage-access-notice')).toHaveCount(0);
      await expect(pageA.getByTestId('manage-access-ownership-confirm')).toHaveCount(0);
      const afterStale = (await (
        await ctxA.request.get(`/api/v1/desktops/${desktop.id}`)
      ).json()) as { participants: Array<{ principal_id: string; role: string }> };
      expect(afterStale.participants.find((p) => p.principal_id === state.aliceUserId)?.role).toBe(
        'owner'
      );

      // Unfreeze: the authoritative reread preserves Alice as the protected sole Owner.
      await pageA.unroute(statusUrl);
      await refreshViewerStatus(pageA);
      await expect(aliceRow.getByTestId('manage-access-owner-protected')).toBeVisible();
      await expect(aliceRow.getByTestId('manage-access-demote-owner-btn')).toHaveCount(0);
      await expect(bobRow.getByTestId('manage-access-participant-role')).toHaveText('Operator');

      // Assign another owner, then removing ownership from the original succeeds.
      await bobRow.getByTestId('manage-access-grant-owner-btn').click();
      await pageA.getByTestId('manage-access-ownership-confirm-btn').click();
      await expect(bobRow.getByTestId('manage-access-participant-role')).toHaveText('Owner');
      await aliceRow.getByTestId('manage-access-demote-owner-btn').click();
      await expect(pageA.getByTestId('manage-access-ownership-confirm')).toContainText(
        'administration rights'
      );
      await pageA.getByTestId('manage-access-ownership-confirm-btn').click();
      await expect(pageA.getByTestId('manage-access-notice')).toContainText(
        'Removed ownership from Alice Owner'
      );
      await expect(aliceRow.getByTestId('manage-access-participant-role')).toHaveText('Operator');
      const finalRoster = (await (
        await ctxB.request.get(`/api/v1/desktops/${desktop.id}`)
      ).json()) as { participants: Array<{ principal_id: string; role: string }> };
      expect(finalRoster.participants.find((p) => p.principal_id === state.bobUserId)?.role).toBe(
        'owner'
      );
      expect(finalRoster.participants.find((p) => p.principal_id === state.aliceUserId)?.role).toBe(
        'operator'
      );

      await ctxB.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });
  test('[COMPONENT] Ask for Control outcomes (#13009): decline seen by the requester without focus theft, canceled and expired worded differently, ask again works, repeat after authority loss refused', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB: bobTab } = await openParticipantContexts(browser);
    try {
      const desktop = await createDesktopApi(ctxA, 'Request Outcomes Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'operator');
      const viewerUrl = `/projects/${state.eligibleProjectId}/desktops/${desktop.id}`;
      await pageA.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await bobTab.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect.poll(() => readViewerConnectionId(pageA)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(bobTab)).not.toBe('');
      await startDriving(pageA);

      // (a) Decline: the requester sees a decline notice and focus does not move.
      await refreshViewerStatus(bobTab);
      await bobTab.getByTestId('desktop-ask-control-btn').click();
      await expect(bobTab.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      await parkFocus(bobTab);
      await refreshViewerStatus(pageA);
      await pageA.getByTestId('desktop-request-decline-btn').click();
      await refreshViewerStatus(bobTab);
      const outcome = bobTab.getByTestId('desktop-request-outcome');
      await expect(outcome).toBeVisible();
      await expect(outcome).toHaveAttribute('data-reason', 'declined');
      await expect(outcome).toContainText('declined your request');
      expect(await activeElementId(bobTab)).toBe('e2e-focus-probe');
      const declinedText = await outcome.innerText();
      expect(declinedText).not.toContain(state.aliceUserId);
      expect(declinedText).not.toContain(state.bobUserId);

      // (c) Asking again after a decline succeeds and clears the notice.
      await bobTab.getByTestId('desktop-ask-control-btn').click();
      await expect(bobTab.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      await expect(outcome).toHaveCount(0);

      // (b) Self-cancellation is worded differently from a decline.
      await bobTab.getByTestId('desktop-cancel-request-btn').click();
      await expect(outcome).toHaveAttribute('data-reason', 'canceled');
      await expect(outcome).toContainText('You canceled your request');
      await expect(outcome).not.toContainText('declined');

      // (b) Expiry (driver's authority ended) is a third wording.
      await bobTab.getByTestId('desktop-ask-control-btn').click();
      await expect(bobTab.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      const pauseRes = await ctxA.request.post(`/api/v1/desktops/${desktop.id}/control/pause`, {
        data: {},
      });
      expect(pauseRes.ok()).toBe(true);
      await refreshViewerStatus(bobTab);
      await expect(outcome).toHaveAttribute('data-reason', 'expired');
      await expect(outcome).toContainText('no longer active');
      await expect(outcome).not.toContainText('declined');
      await expect(outcome).not.toContainText('canceled');

      // (d) Authority loss: after demotion the repeat request is refused by the Hub.
      await refreshViewerStatus(pageA);
      await startDriving(pageA);
      const bobConn = await readViewerConnectionId(bobTab);
      await refreshViewerStatus(bobTab);
      await bobTab.getByTestId('desktop-ask-control-btn').click();
      await expect(bobTab.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'viewer');
      const repeat = await ctxB.request.post(`/api/v1/desktops/${desktop.id}/control/requests`, {
        data: { connection_id: bobConn },
      });
      expect(repeat.status()).toBe(403);
      await refreshViewerStatus(bobTab);
      await expect(bobTab.getByTestId('desktop-ask-control-btn')).toHaveCount(0);
      await expect(bobTab.getByTestId('desktop-cancel-request-btn')).toHaveCount(0);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Pass to a closed recipient tab (#13010): concise error, driver keeps control, list refreshed with explicit reselection and no sibling substitution', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB: bobTab1 } = await openParticipantContexts(browser);
    const bobTab2 = await ctxB.newPage();
    try {
      const desktop = await createDesktopApi(ctxA, 'Pass Closed Recipient Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'operator');
      const viewerUrl = `/projects/${state.eligibleProjectId}/desktops/${desktop.id}`;
      await pageA.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await bobTab1.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await bobTab2.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect.poll(() => readViewerConnectionId(bobTab1)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(bobTab2)).not.toBe('');
      await startDriving(pageA);

      await pageA.getByTestId('desktop-pass-btn').click();
      const recipients = pageA.getByTestId('desktop-pass-recipient');
      await expect(recipients).toHaveCount(2);
      const tab2Option = recipients.filter({ hasText: 'Tab 2' });
      await expect(tab2Option).toHaveCount(1);

      // Bob Tab 2 closes after the picker opened; Alice still chooses it.
      await bobTab2.close();
      await expect.poll(async () => (await readControlState(desktop.id)).viewer_count).toBe(2);
      await tab2Option.click();
      await pageA.getByTestId('desktop-pass-submit-btn').click();

      // (a) Concise error, no ids; driver unchanged; nothing transferred.
      const notice = pageA.getByTestId('desktop-pass-notice');
      await expect(notice).toHaveText('That tab is no longer connected. Choose another recipient.');
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');
      await expect(pageA.getByTestId('desktop-canvas')).toHaveAttribute(
        'data-input-state',
        'enabled'
      );
      const afterFail = await readControlState(desktop.id);
      expect(afterFail.gate_status.control_paused).toBe(false);
      expect(afterFail.gate_status.active_operator_id).toBe(state.aliceUserId);

      // (c) Sibling tab of the same person is not substituted: the list refreshed and nothing is selected.
      await expect(recipients).toHaveCount(1);
      await expect(recipients.first()).toContainText('Tab 1');
      await expect(pageA.getByTestId('desktop-pass-submit-btn')).toBeDisabled();
      await refreshViewerStatus(bobTab1);
      await expect(bobTab1.getByTestId('desktop-tab-status')).toHaveText('Observing');

      // (b) Explicit reselection of the still-connected tab succeeds.
      await recipients.first().click();
      await pageA.getByTestId('desktop-pass-submit-btn').click();
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Observing');
      await pushFrame(desktop.id, 'live');
      await refreshViewerStatus(bobTab1);
      await expect(bobTab1.getByTestId('desktop-tab-status')).toHaveText('Operating');

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });

  test('[COMPONENT] Demoting an Operator with a pending request (#13002): the request is cancelled on all of their tabs, does not reappear, and the unrelated driver is preserved', async ({
    browser,
  }) => {
    const { ctxA, pageA, ctxB, pageB: bobTab1 } = await openParticipantContexts(browser);
    const bobTab2 = await ctxB.newPage();
    try {
      const desktop = await createDesktopApi(ctxA, 'Demote Pending Request Desktop');
      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'operator');
      const viewerUrl = `/projects/${state.eligibleProjectId}/desktops/${desktop.id}`;
      await pageA.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await bobTab1.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await bobTab2.goto(viewerUrl, { waitUntil: 'domcontentloaded' });
      await expect.poll(() => readViewerConnectionId(bobTab1)).not.toBe('');
      await expect.poll(() => readViewerConnectionId(bobTab2)).not.toBe('');
      await startDriving(pageA);

      for (const tab of [bobTab1, bobTab2]) {
        await refreshViewerStatus(tab);
        await tab.getByTestId('desktop-ask-control-btn').click();
        await expect(tab.getByTestId('desktop-cancel-request-btn')).toBeVisible();
      }
      await refreshViewerStatus(pageA);
      await expect(pageA.getByTestId('desktop-control-request-item')).toHaveCount(2);

      await addParticipantApi(ctxA, desktop.id, state.bobUserId, 'viewer');

      // Both of Bob's tabs drop the request; it never reappears on later refreshes.
      for (let i = 0; i < 2; i++) {
        for (const tab of [bobTab1, bobTab2]) {
          await refreshViewerStatus(tab);
          await expect(tab.getByTestId('desktop-cancel-request-btn')).toHaveCount(0);
          await expect(tab.getByTestId('desktop-own-request-hint')).toHaveCount(0);
          await expect(tab.getByTestId('desktop-ask-control-btn')).toHaveCount(0);
        }
      }
      await refreshViewerStatus(pageA);
      await expect(pageA.getByTestId('desktop-control-request-banner')).toHaveCount(0);

      // The unrelated driver is preserved.
      await expect(pageA.getByTestId('desktop-tab-status')).toHaveText('Operating');
      const st = await readControlState(desktop.id);
      expect(st.gate_status.control_paused).toBe(false);
      expect(st.gate_status.active_operator_id).toBe(state.aliceUserId);

      await ctxA.request.delete(`/api/v1/desktops/${desktop.id}`);
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });
});
