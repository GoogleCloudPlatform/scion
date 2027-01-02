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
 * Real-browser Playwright verification for `<scion-agent-avatar>` motion loops
 * and held activity-state transitions (ptone/scion#13514).
 *
 * Exercises computed CSS animation transforms, positive per-agent stagger
 * delays, mid-loop held transitions, latest-state-wins, cancellation on return
 * to the current state, reduced-motion, and offscreen immediate updates.
 */

import { test, expect, type Page } from '@playwright/test';

const FIXTURE_HTML = `<!doctype html>
<html>
  <head><meta charset="utf-8" /></head>
  <body>
    <div id="stage"></div>
    <script type="module">
      import '/src/components/shared/avatars/agent-avatar.ts';
      window.__avatarReady = true;
    </script>
  </body>
</html>`;

async function openAvatarFixture(page: Page): Promise<void> {
  await page.route('**/avatar-motion-fixture.html', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'text/html; charset=utf-8',
      body: FIXTURE_HTML,
    })
  );
  await page.goto('/avatar-motion-fixture.html', { waitUntil: 'domcontentloaded' });
  await page.waitForFunction(
    () => (window as unknown as { __avatarReady?: boolean }).__avatarReady === true
  );
}

test('first loop starts from center with non-negative staggered delays across siblings', async ({
  page,
}) => {
  await openAvatarFixture(page);

  const result = await page.evaluate(async () => {
    const stage = document.getElementById('stage')!;
    const makeAvatar = (seed: string): HTMLElement & { updateComplete: Promise<boolean> } => {
      const el = document.createElement('scion-agent-avatar') as HTMLElement & {
        body: string;
        state: string;
        animated: boolean;
        phaseSeed: string;
        placement: string;
        size: number;
        updateComplete: Promise<boolean>;
      };
      el.body = 'pip';
      el.state = 'active';
      el.animated = true;
      el.phaseSeed = seed;
      el.placement = 'rail';
      el.size = 36;
      stage.appendChild(el);
      return el;
    };

    const a = makeAvatar('agent-alpha');
    const b = makeAvatar('agent-beta');
    await Promise.all([a.updateComplete, b.updateComplete]);

    const slideA = a.shadowRoot!.querySelector('.slide')!;
    const slideB = b.shadowRoot!.querySelector('.slide')!;
    const styleA = getComputedStyle(slideA);
    const styleB = getComputedStyle(slideB);

    return {
      delayA: parseFloat(styleA.animationDelay),
      delayB: parseFloat(styleB.animationDelay),
      transformA: styleA.transform,
      transformB: styleB.transform,
    };
  });

  expect(result.delayA).toBeGreaterThanOrEqual(0);
  expect(result.delayA).toBeLessThan(2.5);
  expect(result.delayB).toBeGreaterThanOrEqual(0);
  expect(result.delayB).toBeLessThan(2.5);
  expect(result.delayA).not.toBe(result.delayB);
  expect(['none', 'matrix(1, 0, 0, 1, 0, 0)']).toContain(result.transformA);
  expect(['none', 'matrix(1, 0, 0, 1, 0, 0)']).toContain(result.transformB);
});

test('active-to-idle state change is held mid-loop and applies at loop boundary at center', async ({
  page,
}) => {
  await openAvatarFixture(page);

  const result = await page.evaluate(async () => {
    const stage = document.getElementById('stage')!;
    const el = document.createElement('scion-agent-avatar') as HTMLElement & {
      body: string;
      state: string;
      animated: boolean;
      phaseSeed: string;
      placement: string;
      size: number;
      updateComplete: Promise<boolean>;
    };
    el.body = 'pip';
    el.state = 'active';
    el.animated = true;
    el.phaseSeed = 'agent-boundary-check';
    el.placement = 'rail';
    el.size = 36;
    stage.appendChild(el);
    await el.updateComplete;

    const svg = el.shadowRoot!.querySelector('svg')!;
    const slide = el.shadowRoot!.querySelector('.slide')!;

    // Speed up the real CSS animation slightly (4x) once started so the test
    // runs quickly while still using real browser animationiteration events
    // and real computed styles.
    await new Promise<void>((resolve) => {
      svg.addEventListener(
        'animationstart',
        (ev) => {
          if (ev.animationName === 'avatar-shift') {
            resolve();
          }
        },
        { once: true }
      );
      // Fast-forward through any positive start delay so the loop begins immediately.
      for (const anim of svg.getAnimations({ subtree: true })) {
        anim.playbackRate = 4;
      }
    });

    // Wait until ~25% through the 2.5s loop (at 4x playbackRate, ~160ms).
    await new Promise((r) => setTimeout(r, 160));

    const midMatrix = new DOMMatrixReadOnly(getComputedStyle(slide).transform);
    const midTx = midMatrix.m41;

    // Request transition to idle mid-loop.
    const requestedAt = performance.now();
    el.state = 'idle';
    await el.updateComplete;

    const stateImmediatelyAfterSet = svg.getAttribute('data-state');
    const classImmediatelyAfterSet = svg.classList.contains('state-active');

    // Wait for the primary loop iteration to complete and commit 'idle'.
    const committed = await new Promise<{
      elapsedMs: number;
      stateAfter: string | null;
      slideTransformAfter: string;
    }>((resolve) => {
      const check = (): void => {
        if (svg.getAttribute('data-state') === 'idle') {
          resolve({
            elapsedMs: performance.now() - requestedAt,
            stateAfter: svg.getAttribute('data-state'),
            slideTransformAfter: getComputedStyle(slide).transform,
          });
          return;
        }
        requestAnimationFrame(check);
      };
      requestAnimationFrame(check);
    });

    return {
      midTx,
      stateImmediatelyAfterSet,
      classImmediatelyAfterSet,
      ...committed,
    };
  });

  // Confirm we were genuinely off-center mid-loop when the change arrived.
  expect(Math.abs(result.midTx)).toBeGreaterThan(1);
  // Confirm the change was held rather than applied immediately.
  expect(result.stateImmediatelyAfterSet).toBe('active');
  expect(result.classImmediatelyAfterSet).toBe(true);
  // Confirm it applied after the loop finished (~465ms remaining at 4x), at center.
  expect(result.stateAfter).toBe('idle');
  expect(result.elapsedMs).toBeGreaterThan(200);
  expect(['none', 'matrix(1, 0, 0, 1, 0, 0)']).toContain(result.slideTransformAfter);
});

test('rapid mid-loop changes apply only latest state and returning to current state cancels pending change', async ({
  page,
}) => {
  await openAvatarFixture(page);

  const result = await page.evaluate(async () => {
    const stage = document.getElementById('stage')!;
    const el = document.createElement('scion-agent-avatar') as HTMLElement & {
      body: string;
      state: string;
      animated: boolean;
      phaseSeed: string;
      placement: string;
      size: number;
      updateComplete: Promise<boolean>;
    };
    el.body = 'rotor';
    el.state = 'active';
    el.animated = true;
    el.phaseSeed = 'agent-rapid-check';
    el.placement = 'rail';
    el.size = 36;
    stage.appendChild(el);
    await el.updateComplete;

    const svg = el.shadowRoot!.querySelector('svg')!;
    const seenStates: string[] = [];
    const observer = new MutationObserver(() => {
      const s = svg.getAttribute('data-state');
      if (s) seenStates.push(s);
    });
    observer.observe(svg, { attributes: true, attributeFilter: ['data-state'] });

    const waitShiftEvent = (type: 'animationstart' | 'animationiteration'): Promise<void> =>
      new Promise<void>((resolve) => {
        const handler = (ev: Event): void => {
          if ((ev as AnimationEvent).animationName === 'avatar-shift') {
            svg.removeEventListener(type, handler);
            resolve();
          }
        };
        svg.addEventListener(type, handler);
      });

    const startPromise = waitShiftEvent('animationstart');
    for (const anim of svg.getAnimations({ subtree: true })) {
      anim.playbackRate = 5;
    }
    await startPromise;

    // 1. Change away and back to 'active' -> cancels pending change.
    el.state = 'idle';
    await el.updateComplete;
    el.state = 'active';
    await el.updateComplete;
    await waitShiftEvent('animationiteration');
    await el.updateComplete;
    const stateAfterCancel = svg.getAttribute('data-state');

    // 2. Several rapid changes within one loop -> only latest ('error') applies.
    el.state = 'idle';
    await el.updateComplete;
    el.state = 'waiting';
    await el.updateComplete;
    el.state = 'error';
    await el.updateComplete;
    const stateMidLoop = svg.getAttribute('data-state');

    await waitShiftEvent('animationiteration');
    await el.updateComplete;
    const stateAfterBoundary = svg.getAttribute('data-state');
    observer.disconnect();

    return { stateAfterCancel, stateMidLoop, stateAfterBoundary, seenStates };
  });

  expect(result.stateAfterCancel).toBe('active');
  expect(result.stateMidLoop).toBe('active');
  expect(result.stateAfterBoundary).toBe('error');
  expect(result.seenStates).toEqual(['error']);
});

test('reduced motion and offscreen apply state changes immediately without waiting', async ({
  page,
}) => {
  await openAvatarFixture(page);

  // Offscreen test first (default motion preference).
  const offscreenResult = await page.evaluate(async () => {
    const stage = document.getElementById('stage')!;
    const spacer = document.createElement('div');
    spacer.style.height = '3000px';
    stage.appendChild(spacer);

    const el = document.createElement('scion-agent-avatar') as HTMLElement & {
      body: string;
      state: string;
      animated: boolean;
      phaseSeed: string;
      placement: string;
      size: number;
      updateComplete: Promise<boolean>;
    };
    el.body = 'fin';
    el.state = 'active';
    el.animated = true;
    el.phaseSeed = 'agent-offscreen-check';
    el.placement = 'rail';
    el.size = 36;
    stage.appendChild(el);
    await el.updateComplete;

    const svg = el.shadowRoot!.querySelector('svg')!;
    // Wait for IntersectionObserver to mark it offscreen.
    await new Promise<void>((resolve) => {
      const check = (): void => {
        if (svg.classList.contains('offscreen')) {
          resolve();
          return;
        }
        requestAnimationFrame(check);
      };
      requestAnimationFrame(check);
    });

    const playState = getComputedStyle(el.shadowRoot!.querySelector('.slide')!).animationPlayState;
    el.state = 'idle';
    await el.updateComplete;
    return {
      playState,
      stateAfter: svg.getAttribute('data-state'),
    };
  });

  expect(offscreenResult.playState).toBe('paused');
  expect(offscreenResult.stateAfter).toBe('idle');

  // Reduced motion test.
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await openAvatarFixture(page);

  const reducedResult = await page.evaluate(async () => {
    const stage = document.getElementById('stage')!;
    const el = document.createElement('scion-agent-avatar') as HTMLElement & {
      body: string;
      state: string;
      animated: boolean;
      phaseSeed: string;
      placement: string;
      size: number;
      updateComplete: Promise<boolean>;
    };
    el.body = 'pip';
    el.state = 'active';
    el.animated = true;
    el.phaseSeed = 'agent-reduced-check';
    el.placement = 'rail';
    el.size = 36;
    stage.appendChild(el);
    await el.updateComplete;

    const svg = el.shadowRoot!.querySelector('svg')!;
    const animName = getComputedStyle(el.shadowRoot!.querySelector('.slide')!).animationName;
    el.state = 'idle';
    await el.updateComplete;
    return {
      motionEnabled: svg.classList.contains('motion-enabled'),
      animName,
      stateAfter: svg.getAttribute('data-state'),
    };
  });

  expect(reducedResult.motionEnabled).toBe(false);
  expect(reducedResult.animName).toBe('none');
  expect(reducedResult.stateAfter).toBe('idle');
});

test('every animated state starts and ends at neutral computed transform in the browser', async ({
  page,
}) => {
  await openAvatarFixture(page);

  const checks = await page.evaluate(async () => {
    const stage = document.getElementById('stage')!;
    const states = ['idle', 'active', 'suspended', 'waiting', 'error'] as const;
    const results: Array<{
      state: string;
      animationName: string;
      startTransform: string;
      endTransform: string;
      startIsIdentity: boolean;
      endIsIdentity: boolean;
    }> = [];

    const isIdentityTransform = (transform: string): boolean => {
      if (transform === 'none') return true;
      const m = new DOMMatrixReadOnly(transform);
      const eps = 1e-4;
      return (
        Math.abs(m.a - 1) < eps &&
        Math.abs(m.b) < eps &&
        Math.abs(m.c) < eps &&
        Math.abs(m.d - 1) < eps &&
        Math.abs(m.e) < eps &&
        Math.abs(m.f) < eps
      );
    };

    for (const st of states) {
      stage.innerHTML = '';
      const el = document.createElement('scion-agent-avatar') as HTMLElement & {
        body: string;
        state: string;
        animated: boolean;
        phaseSeed: string;
        placement: string;
        size: number;
        updateComplete: Promise<boolean>;
      };
      el.body = 'rotor';
      el.state = st;
      el.animated = true;
      el.phaseSeed = '';
      el.placement = 'rail';
      el.size = 36;
      stage.appendChild(el);
      await el.updateComplete;

      const svg = el.shadowRoot!.querySelector('svg')!;
      const anims = svg.getAnimations({ subtree: true });
      for (const anim of anims) {
        const timing = anim.effect?.getComputedTiming();
        const delay = Number(timing?.delay ?? 0);
        const duration = Number(timing?.duration ?? 0);
        const target = (anim.effect as KeyframeEffect | null)?.target as Element | null;
        if (!target || duration <= 0) continue;

        anim.pause();
        anim.currentTime = delay;
        const startTransform = getComputedStyle(target).transform;
        anim.currentTime = delay + duration;
        const endTransform = getComputedStyle(target).transform;

        results.push({
          state: st,
          animationName: (anim as CSSAnimation).animationName ?? 'unknown',
          startTransform,
          endTransform,
          startIsIdentity: isIdentityTransform(startTransform),
          endIsIdentity: isIdentityTransform(endTransform),
        });
      }
    }
    return results;
  });

  expect(checks.length).toBeGreaterThanOrEqual(8);
  for (const check of checks) {
    expect(
      check.startIsIdentity,
      `${check.state} / ${check.animationName} startTransform=${check.startTransform}`
    ).toBe(true);
    expect(
      check.endIsIdentity,
      `${check.state} / ${check.animationName} endTransform=${check.endTransform}`
    ).toBe(true);
  }
});
