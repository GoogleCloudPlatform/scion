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
 * Exercises:
 * - Immediate `idle -> active` (thinking) start from center with 0s delay
 * - Mid-loop held `active -> idle` transition committing at loop boundary at center
 * - Short `idle -> active -> idle` sequence starting active immediately and
 *   holding the return to idle until the thinking loop finishes at center
 * - Latest-state-wins and cancel-on-return during a held loop
 * - Immediate updates under reduced motion, offscreen, and `-> static`
 * - Neutral computed start/end transforms across all animated states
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

test('idle -> active applies immediately from center with 0s animation delay', async ({ page }) => {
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
    el.state = 'idle';
    el.animated = true;
    el.phaseSeed = 'agent-alpha';
    el.placement = 'rail';
    el.size = 36;
    stage.appendChild(el);
    await el.updateComplete;

    const svg = el.shadowRoot!.querySelector('svg')!;
    const character = el.shadowRoot!.querySelector('.character')!;
    const idleDelay = parseFloat(getComputedStyle(character).animationDelay);

    // Wait briefly so idle's avatar-breathe loop is actively running mid-cycle.
    await new Promise((r) => setTimeout(r, 150));

    // Switch idle -> active: must apply immediately without waiting for avatar-breathe.
    el.state = 'active';
    await el.updateComplete;

    const slide = el.shadowRoot!.querySelector('.slide')!;
    const slideStyle = getComputedStyle(slide);

    return {
      idleDelay,
      stateImmediatelyAfterSet: svg.getAttribute('data-state'),
      hasActiveClass: svg.classList.contains('state-active'),
      activeDelay: parseFloat(slideStyle.animationDelay),
      activeStartTransform: slideStyle.transform,
    };
  });

  expect(result.idleDelay).toBe(0);
  expect(result.stateImmediatelyAfterSet).toBe('active');
  expect(result.hasActiveClass).toBe(true);
  expect(result.activeDelay).toBe(0);
  expect(['none', 'matrix(1, 0, 0, 1, 0, 0)']).toContain(result.activeStartTransform);
});

test('active -> idle is held mid-loop and applies at loop boundary at center', async ({ page }) => {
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

    // Speed up the real CSS animation (4x) once the browser starts it, then
    // sample until the slide is genuinely off-center mid-loop so the test is
    // free of fixed-sleep timing variance across Chromium, Firefox, and WebKit.
    void getComputedStyle(slide).transform;
    for (const anim of svg.getAnimations({ subtree: true })) {
      anim.playbackRate = 4;
    }

    const midTx = await new Promise<number>((resolve) => {
      const check = (): void => {
        for (const anim of svg.getAnimations({ subtree: true })) {
          if (anim.playbackRate !== 4) anim.playbackRate = 4;
        }
        const tx = new DOMMatrixReadOnly(getComputedStyle(slide).transform).m41;
        if (Math.abs(tx) > 1.5) {
          resolve(tx);
          return;
        }
        requestAnimationFrame(check);
      };
      requestAnimationFrame(check);
    });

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

test('short idle -> active -> idle starts active immediately and holds return to idle until loop ends', async ({
  page,
}) => {
  await openAvatarFixture(page);

  const result = await page.evaluate(async () => {
    const stage = document.getElementById('stage')!;
    const el = document.createElement('scion-agent-avatar') as HTMLElement & {
      body: string;
      state: string;
      animated: boolean;
      placement: string;
      size: number;
      updateComplete: Promise<boolean>;
    };
    el.body = 'pip';
    el.state = 'idle';
    el.animated = true;
    el.placement = 'rail';
    el.size = 36;
    stage.appendChild(el);
    await el.updateComplete;

    const svg = el.shadowRoot!.querySelector('svg')!;
    const slide = el.shadowRoot!.querySelector('.slide')!;

    // 1. idle -> active applies immediately.
    el.state = 'active';
    await el.updateComplete;
    const stateAfterActive = svg.getAttribute('data-state');

    void getComputedStyle(slide).transform;
    for (const anim of svg.getAnimations({ subtree: true })) {
      anim.playbackRate = 4;
    }

    // 2. Immediately request idle (short burst) -> must be held until active loop completes.
    const requestedAt = performance.now();
    el.state = 'idle';
    await el.updateComplete;
    const stateImmediatelyAfterIdle = svg.getAttribute('data-state');

    // Wait for the active loop to finish and commit idle at center.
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
      stateAfterActive,
      stateImmediatelyAfterIdle,
      ...committed,
    };
  });

  expect(result.stateAfterActive).toBe('active');
  expect(result.stateImmediatelyAfterIdle).toBe('active');
  expect(result.stateAfter).toBe('idle');
  // Full 2.5s loop at 4x playbackRate is ~625ms.
  expect(result.elapsedMs).toBeGreaterThan(350);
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

    const waitShiftIteration = (): Promise<void> =>
      new Promise<void>((resolve) => {
        const handler = (ev: Event): void => {
          if ((ev as AnimationEvent).animationName === 'avatar-shift') {
            svg.removeEventListener('animationiteration', handler);
            resolve();
          }
        };
        svg.addEventListener('animationiteration', handler);
      });

    for (const anim of svg.getAnimations({ subtree: true })) {
      anim.playbackRate = 5;
    }

    // 1. Change away and back to 'active' -> cancels pending change.
    el.state = 'idle';
    await el.updateComplete;
    el.state = 'active';
    await el.updateComplete;
    await waitShiftIteration();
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

    await waitShiftIteration();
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

test('reduced motion, offscreen, and static apply state changes immediately without waiting', async ({
  page,
}) => {
  await openAvatarFixture(page);

  // Offscreen + static test first (default motion preference).
  const offscreenAndStaticResult = await page.evaluate(async () => {
    const stage = document.getElementById('stage')!;

    // Onscreen active -> static applies immediately.
    const onscreenEl = document.createElement('scion-agent-avatar') as HTMLElement & {
      body: string;
      state: string;
      animated: boolean;
      placement: string;
      size: number;
      updateComplete: Promise<boolean>;
    };
    onscreenEl.body = 'pip';
    onscreenEl.state = 'active';
    onscreenEl.animated = true;
    onscreenEl.placement = 'rail';
    onscreenEl.size = 36;
    stage.appendChild(onscreenEl);
    await onscreenEl.updateComplete;
    onscreenEl.state = 'static';
    await onscreenEl.updateComplete;
    const staticStateAfter = onscreenEl
      .shadowRoot!.querySelector('svg')!
      .getAttribute('data-state');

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
      staticStateAfter,
      playState,
      stateAfter: svg.getAttribute('data-state'),
    };
  });

  expect(offscreenAndStaticResult.staticStateAfter).toBe('static');
  expect(offscreenAndStaticResult.playState).toBe('paused');
  expect(offscreenAndStaticResult.stateAfter).toBe('idle');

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
