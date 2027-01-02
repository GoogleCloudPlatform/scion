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

// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from 'vitest';

import './agent-avatar.js';
import { ScionAgentAvatar, resolveAvatarVariant } from './agent-avatar.js';
import { POCKET_BOT_BODIES, POCKET_BOT_BODY_IDS } from './pocket-bots.js';
import { POCKET_BOT_CATALOG } from './pocket-bots-fixture.js';
import { POCKET_BOT_FINISH_IDS } from './pocket-bots-palettes.js';
import {
  isHubAvatarMotionEnabled,
  isTerminalAvatarBurstState,
  resolveAgentAvatarState,
  resolveRenderableAvatar,
} from './resolve.js';
import { applyBranding } from '../../../client/branding.js';
import type { AvatarRailState } from './types.js';

async function mountAvatar(
  attrs: Partial<{
    body: string;
    finish: string;
    variant: 'flat' | 'shaded' | '';
    placement: 'hero' | 'conversation' | 'rail' | 'message' | 'list' | 'graph' | 'dense';
    size: number;
    state: AvatarRailState;
    animated: boolean;
    phaseSeed: string;
    decorative: boolean;
    label: string;
  }> = {}
): Promise<ScionAgentAvatar> {
  const el = document.createElement('scion-agent-avatar');
  if (attrs.body !== undefined) el.body = attrs.body;
  if (attrs.finish !== undefined) el.finish = attrs.finish as ScionAgentAvatar['finish'];
  if (attrs.variant !== undefined) el.variant = attrs.variant;
  if (attrs.placement !== undefined) el.placement = attrs.placement;
  if (attrs.size !== undefined) el.size = attrs.size;
  if (attrs.state !== undefined) el.state = attrs.state;
  if (attrs.animated !== undefined) el.animated = attrs.animated;
  if (attrs.phaseSeed !== undefined) el.phaseSeed = attrs.phaseSeed;
  if (attrs.decorative !== undefined) el.decorative = attrs.decorative;
  if (attrs.label !== undefined) el.label = attrs.label;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

afterEach(() => {
  document.body.innerHTML = '';
  vi.restoreAllMocks();
});

describe('Pocket Bots catalog and body definitions', () => {
  it('defines 20 unique bodies × 5 finishes = 100 catalog combinations', () => {
    expect(POCKET_BOT_BODY_IDS).toHaveLength(20);
    expect(POCKET_BOT_FINISH_IDS).toHaveLength(5);
    expect(POCKET_BOT_CATALOG).toHaveLength(100);

    const uniqueIds = new Set(POCKET_BOT_CATALOG.map((entry) => entry.id));
    expect(uniqueIds.size).toBe(100);
  });

  it('gives every body a unique character-specific gesture preset bound to a rendered part', async () => {
    const presets = new Set<string>();
    for (const bodyId of POCKET_BOT_BODY_IDS) {
      const def = POCKET_BOT_BODIES[bodyId];
      const gesture = def.gesture!;
      expect(gesture).toBeDefined();
      expect(gesture.part.length).toBeGreaterThan(0);
      expect(gesture.preset.length).toBeGreaterThan(0);
      presets.add(gesture.preset);

      const el = await mountAvatar({
        body: bodyId,
        finish: def.defaultFinish,
        variant: 'shaded',
        size: 88,
        state: 'active',
        animated: true,
      });
      const svgEl = el.shadowRoot?.querySelector('svg');
      expect(svgEl).not.toBeNull();
      expect(svgEl?.querySelector('[data-layer="shell"]')).not.toBeNull();
      expect(svgEl?.querySelector('[data-layer="face"]')).not.toBeNull();
      expect(svgEl?.querySelector('[data-layer="eyes"]')).not.toBeNull();

      const gestureNodes = svgEl?.querySelectorAll(`[data-part="${gesture.part}"]`);
      expect(gestureNodes?.length ?? 0, `${bodyId} gesture part ${gesture.part}`).toBeGreaterThan(
        0
      );
      expect(
        svgEl?.querySelector(`.gesture-${gesture.preset}`),
        `${bodyId} gesture class .gesture-${gesture.preset}`
      ).not.toBeNull();

      el.remove();
    }
    expect(presets.size).toBe(20);
  });

  it('renders all 100 combinations in both flat and shaded variants cleanly', async () => {
    for (const entry of POCKET_BOT_CATALOG) {
      const el = await mountAvatar({
        body: entry.body,
        finish: entry.finish,
        variant: 'flat',
        size: 28,
      });
      const svgEl = el.shadowRoot?.querySelector('svg');
      expect(svgEl?.getAttribute('data-body')).toBe(entry.body);
      expect(svgEl?.getAttribute('data-finish')).toBe(entry.finish);
      expect(svgEl?.querySelectorAll('linearGradient').length).toBe(0);

      el.variant = 'shaded';
      el.size = 88;
      await el.updateComplete;
      expect(svgEl?.querySelectorAll('linearGradient').length).toBe(5);
      el.remove();
    }
  });
});

describe('<scion-agent-avatar> variant, sizing, and SVG ID scoping', () => {
  it('resolves placement to flat or shaded and allows explicit variant overrides', () => {
    expect(resolveAvatarVariant('', 'hero')).toBe('shaded');
    expect(resolveAvatarVariant('', 'conversation')).toBe('shaded');
    expect(resolveAvatarVariant('', 'rail')).toBe('flat');
    expect(resolveAvatarVariant('', 'message')).toBe('flat');
    expect(resolveAvatarVariant('', 'list')).toBe('flat');
    expect(resolveAvatarVariant('', 'graph')).toBe('flat');
    expect(resolveAvatarVariant('', 'dense')).toBe('flat');
    expect(resolveAvatarVariant('flat', 'hero')).toBe('flat');
    expect(resolveAvatarVariant('shaded', 'rail')).toBe('shaded');
  });

  it('scopes linearGradient IDs uniquely across duplicate instances on the same page', async () => {
    const a = await mountAvatar({ body: 'pip', finish: 'jade', variant: 'shaded', size: 88 });
    const b = await mountAvatar({ body: 'pip', finish: 'jade', variant: 'shaded', size: 88 });

    const idsA = [...(a.shadowRoot?.querySelectorAll('linearGradient') ?? [])].map((g) => g.id);
    const idsB = [...(b.shadowRoot?.querySelectorAll('linearGradient') ?? [])].map((g) => g.id);

    expect(idsA).toHaveLength(5);
    expect(idsB).toHaveLength(5);
    for (const id of idsA) {
      expect(idsB).not.toContain(id);
    }

    const htmlA = a.shadowRoot?.innerHTML ?? '';
    const htmlB = b.shadowRoot?.innerHTML ?? '';
    const refsA = [...htmlA.matchAll(/url\(#([^)]+)\)/g)].map((m) => m[1]);
    const refsB = [...htmlB.matchAll(/url\(#([^)]+)\)/g)].map((m) => m[1]);

    expect(refsA.length).toBeGreaterThan(0);
    expect(refsB.length).toBeGreaterThan(0);
    for (const ref of refsA) {
      expect(idsA).toContain(ref);
      expect(idsB).not.toContain(ref);
    }
    for (const ref of refsB) {
      expect(idsB).toContain(ref);
      expect(idsA).not.toContain(ref);
    }
  });

  it('omits fine decorative details at 16 px while retaining core silhouette layers', async () => {
    const hero = await mountAvatar({ body: 'mox', finish: 'copper', variant: 'flat', size: 88 });
    const dense = await mountAvatar({ body: 'mox', finish: 'copper', variant: 'flat', size: 16 });

    const heroPrimitives =
      hero.shadowRoot?.querySelectorAll('[data-layer="accessories-front"] *').length ?? 0;
    const densePrimitives =
      dense.shadowRoot?.querySelectorAll('[data-layer="accessories-front"] *').length ?? 0;

    expect(heroPrimitives).toBeGreaterThan(densePrimitives);
    expect(dense.shadowRoot?.querySelector('[data-layer="shell"] *')).not.toBeNull();
    expect(dense.shadowRoot?.querySelector('[data-layer="face"] rect')).not.toBeNull();
    expect(dense.shadowRoot?.querySelectorAll('.eye').length).toBe(2);
  });

  it('uses 0 0 100 100 viewBox for static placements and constant padded viewBox for rail and conversation placements', async () => {
    const hero = await mountAvatar({ body: 'pip', placement: 'hero', size: 88 });
    expect(hero.shadowRoot?.querySelector('svg')?.getAttribute('viewBox')).toBe('0 0 100 100');

    const dense = await mountAvatar({ body: 'relay', placement: 'dense', size: 16 });
    expect(dense.shadowRoot?.querySelector('svg')?.getAttribute('viewBox')).toBe('0 0 100 100');

    const railStatic = await mountAvatar({
      body: 'fin',
      placement: 'rail',
      size: 36,
      state: 'static',
      animated: false,
    });
    expect(railStatic.shadowRoot?.querySelector('svg')?.getAttribute('viewBox')).toBe(
      '-8 -8 116 116'
    );

    railStatic.state = 'active';
    railStatic.animated = true;
    await railStatic.updateComplete;
    expect(railStatic.shadowRoot?.querySelector('svg')?.getAttribute('viewBox')).toBe(
      '-8 -8 116 116'
    );

    const convStatic = await mountAvatar({
      body: 'fin',
      placement: 'conversation',
      size: 56,
      state: 'static',
      animated: false,
    });
    expect(convStatic.shadowRoot?.querySelector('svg')?.getAttribute('viewBox')).toBe(
      '-8 -8 116 116'
    );

    convStatic.state = 'active';
    convStatic.animated = true;
    await convStatic.updateComplete;
    const convSvg = convStatic.shadowRoot?.querySelector('svg');
    expect(convSvg?.getAttribute('viewBox')).toBe('-8 -8 116 116');
    expect(convSvg?.classList.contains('motion-enabled')).toBe(true);
    expect(convSvg?.classList.contains('state-active')).toBe(true);
  });

  it('falls back safely on unknown body or finish values', async () => {
    const el = await mountAvatar({ body: 'nonexistent', finish: 'ultraviolet', size: 28 });
    const svgEl = el.shadowRoot?.querySelector('svg');
    expect(svgEl?.getAttribute('data-body')).toBe('pip');
    expect(svgEl?.getAttribute('data-finish')).toBe('jade');
  });
});

describe('<scion-agent-avatar> motion contract and accessibility', () => {
  it('defines ±8 SVG unit active slide over 2.5s, matched 2.5s eye glance, 2 Hz bounce, and all 20 body gestures', () => {
    const styles = ScionAgentAvatar.styles.cssText;

    // Active slide uses ±8 SVG units over 2.5s, starting and ending at center (0)
    expect(styles).toMatch(
      /\.avatar\.motion-enabled\.state-active\s+\.slide\s*\{[^}]*animation:\s*avatar-shift\s+2\.5s\s+ease-in-out/
    );
    expect(styles).toMatch(
      /@keyframes\s+avatar-shift\s*\{[\s\S]*?0%,\s*100%\s*\{[^}]*transform:\s*translateX\(0\)[\s\S]*?25%\s*\{[^}]*transform:\s*translateX\(-8px\)[\s\S]*?75%\s*\{[^}]*transform:\s*translateX\(8px\)/
    );

    // Eye glance period matches the 2.5s slide cadence
    expect(styles).toMatch(
      /\.avatar\.motion-enabled\.state-active\s+\.eye\s*\{[^}]*animation:\s*avatar-glance\s+2\.5s\s+ease-in-out/
    );

    // 2 Hz bounce (0.5s period) retained
    expect(styles).toMatch(
      /\.avatar\.motion-enabled\.state-active\s+\.character\s*\{[^}]*animation:\s*avatar-bounce\s+0\.5s\s+ease-in-out/
    );

    // All 20 character-specific active gestures retained
    for (const bodyId of POCKET_BOT_BODY_IDS) {
      const gesture = POCKET_BOT_BODIES[bodyId].gesture!;
      expect(gesture).toBeDefined();
      const preset = gesture.preset;
      expect(styles).toContain(`.avatar.motion-enabled.state-active .gesture-${preset}`);
      expect(styles).toContain(`@keyframes gesture-${preset}`);
    }
  });

  it('defaults to static (animated=false) even for non-static states', async () => {
    const el = await mountAvatar({ body: 'fin', finish: 'jade', state: 'active' });
    const svgEl = el.shadowRoot?.querySelector('svg');
    expect(el.animated).toBe(false);
    expect(svgEl?.classList.contains('motion-static')).toBe(true);
    expect(svgEl?.classList.contains('motion-enabled')).toBe(false);
  });

  it('enables motion for non-static states when animated=true and keeps static still', async () => {
    const el = await mountAvatar({
      body: 'rotor',
      finish: 'honey',
      state: 'active',
      animated: true,
    });
    const svgEl = el.shadowRoot?.querySelector('svg');
    expect(svgEl?.classList.contains('motion-enabled')).toBe(true);
    expect(svgEl?.classList.contains('state-active')).toBe(true);

    el.state = 'static';
    await el.updateComplete;
    expect(svgEl?.classList.contains('motion-enabled')).toBe(false);
    expect(svgEl?.classList.contains('motion-static')).toBe(true);
  });

  it('renders steady error badge and closed suspended eyes regardless of animated flag', async () => {
    const err = await mountAvatar({ body: 'bit', state: 'error', animated: false });
    expect(err.shadowRoot?.querySelector('[data-layer="status-error"]')).not.toBeNull();

    const susp = await mountAvatar({ body: 'pip', state: 'suspended', animated: false });
    const eyePaths = susp.shadowRoot?.querySelectorAll('.eye path') ?? [];
    expect(eyePaths.length).toBe(2);
    expect(susp.shadowRoot?.querySelector('.eye rect')).toBeNull();
  });

  it('respects prefers-reduced-motion: reduce and cleans up media query listener on unmount', async () => {
    const listenerHolder: { fn: ((event: MediaQueryListEvent) => void) | null } = { fn: null };
    const removeEventListener = vi.fn();
    const mql = {
      matches: true,
      media: '(prefers-reduced-motion: reduce)',
      addEventListener: vi.fn((_type: string, fn: (event: MediaQueryListEvent) => void) => {
        listenerHolder.fn = fn;
      }),
      removeEventListener,
    };
    vi.spyOn(window, 'matchMedia').mockReturnValue(mql as unknown as MediaQueryList);

    const el = await mountAvatar({ body: 'pip', state: 'idle', animated: true });
    const svgEl = el.shadowRoot?.querySelector('svg');
    expect(svgEl?.classList.contains('motion-enabled')).toBe(false);

    listenerHolder.fn?.({ matches: false } as MediaQueryListEvent);
    await el.updateComplete;
    expect(svgEl?.classList.contains('motion-enabled')).toBe(true);

    el.remove();
    expect(removeEventListener).toHaveBeenCalledTimes(1);
  });

  it('suspends animation when IntersectionObserver reports offscreen and disconnects on unmount', async () => {
    const observerHolder: { cb: IntersectionObserverCallback | null } = { cb: null };
    const disconnect = vi.fn();
    const observe = vi.fn();

    class MockIntersectionObserver {
      constructor(cb: IntersectionObserverCallback) {
        observerHolder.cb = cb;
      }
      observe = observe;
      disconnect = disconnect;
      unobserve = vi.fn();
    }

    vi.stubGlobal('IntersectionObserver', MockIntersectionObserver);

    const el = await mountAvatar({ body: 'fin', state: 'active', animated: true });
    const svgEl = el.shadowRoot?.querySelector('svg');
    expect(observe).toHaveBeenCalledWith(el);
    expect(svgEl?.classList.contains('offscreen')).toBe(false);

    observerHolder.cb?.(
      [{ target: el, isIntersecting: false } as unknown as IntersectionObserverEntry],
      {} as IntersectionObserver
    );
    await el.updateComplete;
    expect(svgEl?.classList.contains('offscreen')).toBe(true);

    observerHolder.cb?.(
      [{ target: el, isIntersecting: true } as unknown as IntersectionObserverEntry],
      {} as IntersectionObserver
    );
    await el.updateComplete;
    expect(svgEl?.classList.contains('offscreen')).toBe(false);

    el.remove();
    expect(disconnect).toHaveBeenCalledTimes(1);
    vi.unstubAllGlobals();
  });

  it('shares a single IntersectionObserver across many animated instances and skips static ones', async () => {
    let constructorCalls = 0;
    const observe = vi.fn();
    const unobserve = vi.fn();
    const disconnect = vi.fn();

    class MockSharedObserver {
      constructor(_cb: IntersectionObserverCallback) {
        constructorCalls++;
      }
      observe = observe;
      unobserve = unobserve;
      disconnect = disconnect;
    }

    vi.stubGlobal('IntersectionObserver', MockSharedObserver);

    // Static avatars do not create an observer
    const staticEl = await mountAvatar({ body: 'pip', state: 'static', animated: false });
    expect(constructorCalls).toBe(0);
    expect(observe).not.toHaveBeenCalled();

    // Multiple animated avatars share one observer
    const animatedEls: ScionAgentAvatar[] = [];
    for (let i = 0; i < 10; i++) {
      animatedEls.push(await mountAvatar({ body: 'fin', state: 'idle', animated: true }));
    }
    expect(constructorCalls).toBe(1);
    expect(observe).toHaveBeenCalledTimes(10);

    // Removing all but one keeps the shared observer alive
    for (let i = 0; i < 9; i++) {
      animatedEls[i].remove();
    }
    expect(unobserve).toHaveBeenCalledTimes(9);
    expect(disconnect).not.toHaveBeenCalled();

    // Removing the last animated avatar disconnects the shared observer
    animatedEls[9].remove();
    expect(unobserve).toHaveBeenCalledTimes(10);
    expect(disconnect).toHaveBeenCalledTimes(1);

    staticEl.remove();
    vi.unstubAllGlobals();
  });

  it('maps ResolvedAgentAvatar palette to finish and rejects unknown families or bodies', () => {
    expect(resolveRenderableAvatar(undefined)).toBeNull();
    expect(resolveRenderableAvatar(null)).toBeNull();
    expect(
      resolveRenderableAvatar({
        family: 'unknown-pack',
        version: '1',
        body: 'pip',
        palette: 'jade',
      })
    ).toBeNull();
    expect(
      resolveRenderableAvatar({
        family: 'pocket-bots',
        version: '1',
        body: 'bogus',
        palette: 'jade',
      })
    ).toBeNull();

    expect(
      resolveRenderableAvatar({
        family: 'pocket-bots',
        version: '1',
        body: 'crab',
        palette: 'honey',
      })
    ).toEqual({ family: 'pocket-bots', body: 'crab', finish: 'honey' });

    // Unknown palette falls back to the body default finish
    expect(
      resolveRenderableAvatar({ family: 'pocket-bots', version: '1', body: 'pip', palette: 'neon' })
    ).toEqual({ family: 'pocket-bots', body: 'pip', finish: 'jade' });
  });

  it('reads Hub agentAvatarMotion from branding state', () => {
    applyBranding(null);
    expect(isHubAvatarMotionEnabled()).toBe(true);

    applyBranding({
      name: 'Scion',
      shortName: 'Scion',
      attribution: 'shown',
      themeColor: '#3b82f6',
      agentAvatars: 'pocket-bots',
      agentAvatarMotion: 'disabled',
    });
    expect(isHubAvatarMotionEnabled()).toBe(false);

    applyBranding({
      name: 'Scion',
      shortName: 'Scion',
      attribution: 'shown',
      themeColor: '#3b82f6',
      agentAvatars: 'pocket-bots',
      agentAvatarMotion: 'enabled',
    });
    expect(isHubAvatarMotionEnabled()).toBe(true);
    applyBranding(null);
  });

  it('starts and ends every state and gesture @keyframes loop at the neutral centered pose', () => {
    const styles = ScionAgentAvatar.styles.cssText;
    const neutralTokenRe =
      /^(?:none|translateX\(0(?:px)?\)|translateY\(0(?:px)?\)|translate\(0(?:px)?,\s*0(?:px)?\)|rotate\(0(?:deg)?\)|scale\(1\)|scaleX\(1\)|scaleY\(1\))$/;

    const isNeutralTransform = (value: string): boolean => {
      const trimmed = value.trim();
      if (trimmed === 'none') return true;
      const fns = trimmed.match(/[a-zA-Z]+\([^)]*\)/g);
      if (!fns || fns.join(' ') !== trimmed.replace(/\s+/g, ' ')) {
        return false;
      }
      return fns.every((fn) => neutralTokenRe.test(fn));
    };

    const keyframeRegex = /@keyframes\s+([a-z0-9-]+)\s*\{((?:[^{}]|\{[^{}]*\})*)\}/gi;
    const seen = new Set<string>();
    let match: RegExpExecArray | null;
    while ((match = keyframeRegex.exec(styles)) !== null) {
      const [, name, body] = match;
      seen.add(name);
      const stopRegex = /([^{}]+)\{([^{}]*)\}/g;
      let startBlock: string | null = null;
      let endBlock: string | null = null;
      let stopMatch: RegExpExecArray | null;
      while ((stopMatch = stopRegex.exec(body)) !== null) {
        const selectors = stopMatch[1]
          .split(',')
          .map((s) => s.trim())
          .filter(Boolean);
        if (selectors.includes('0%') || selectors.includes('from')) {
          startBlock = stopMatch[2];
        }
        if (selectors.includes('100%') || selectors.includes('to')) {
          endBlock = stopMatch[2];
        }
      }
      expect(startBlock, `${name} missing 0% keyframe`).not.toBeNull();
      expect(endBlock, `${name} missing 100% keyframe`).not.toBeNull();

      for (const [label, block] of [
        ['0%', startBlock!],
        ['100%', endBlock!],
      ] as const) {
        const transformMatch = /transform\s*:\s*([^;]+)/.exec(block);
        expect(transformMatch, `${name} ${label} missing transform`).not.toBeNull();
        expect(
          isNeutralTransform(transformMatch![1]),
          `${name} ${label} transform "${transformMatch![1].trim()}" is not neutral`
        ).toBe(true);

        const opacityMatch = /opacity\s*:\s*([^;]+)/.exec(block);
        if (opacityMatch) {
          expect(Number(opacityMatch[1].trim()), `${name} ${label} opacity`).toBe(1);
        }
      }
    }

    // 8 core state keyframes + 20 body gesture keyframes = 28 total
    expect(seen.size).toBe(28);
  });

  it('applies idle -> active (and other transitions out of idle) immediately with no phase delay', async () => {
    const el = await mountAvatar({
      body: 'pip',
      state: 'idle',
      animated: true,
      phaseSeed: 'agent-idle-immediate',
    });
    const svgEl = el.shadowRoot!.querySelector('svg')!;
    expect(svgEl.classList.contains('state-idle')).toBe(true);
    expect(svgEl.getAttribute('data-state')).toBe('idle');
    expect(svgEl.getAttribute('style')).toBeNull();

    // idle -> active applies immediately without waiting for avatar-breathe
    el.state = 'active';
    await el.updateComplete;
    expect(svgEl.classList.contains('state-active')).toBe(true);
    expect(svgEl.getAttribute('data-state')).toBe('active');
    expect(svgEl.getAttribute('style')).toBeNull();

    // Verify other transitions out of idle are also immediate
    const el2 = await mountAvatar({ body: 'fin', state: 'idle', animated: true });
    const svgEl2 = el2.shadowRoot!.querySelector('svg')!;
    el2.state = 'waiting';
    await el2.updateComplete;
    expect(svgEl2.getAttribute('data-state')).toBe('waiting');
  });

  it('holds active -> idle mid-loop until the primary loop iteration completes', async () => {
    const dispatchAnim = (svgEl: SVGSVGElement, type: string, animationName: string): void => {
      const ev = new Event(type, { bubbles: true }) as Event & { animationName: string };
      ev.animationName = animationName;
      svgEl.dispatchEvent(ev);
    };

    const el = await mountAvatar({
      body: 'pip',
      state: 'active',
      animated: true,
      phaseSeed: 'agent-hold-1',
    });
    const svgEl = el.shadowRoot!.querySelector('svg')!;
    expect(svgEl.classList.contains('state-active')).toBe(true);
    expect(svgEl.getAttribute('data-state')).toBe('active');
    expect(svgEl.getAttribute('style')).toBeNull();

    // Change to idle mid-loop: must be held
    el.state = 'idle';
    await el.updateComplete;
    expect(svgEl.classList.contains('state-active')).toBe(true);
    expect(svgEl.getAttribute('data-state')).toBe('active');

    // Non-primary bounce iteration must not commit the pending change
    dispatchAnim(svgEl, 'animationiteration', 'avatar-bounce');
    await el.updateComplete;
    expect(svgEl.classList.contains('state-active')).toBe(true);

    // Primary shift loop iteration commits the pending change
    dispatchAnim(svgEl, 'animationiteration', 'avatar-shift');
    await el.updateComplete;
    expect(svgEl.classList.contains('state-idle')).toBe(true);
    expect(svgEl.getAttribute('data-state')).toBe('idle');
  });

  it('handles short idle -> active -> idle by starting active immediately and holding return to idle', async () => {
    const dispatchAnim = (svgEl: SVGSVGElement, type: string, animationName: string): void => {
      const ev = new Event(type, { bubbles: true }) as Event & { animationName: string };
      ev.animationName = animationName;
      svgEl.dispatchEvent(ev);
    };

    const el = await mountAvatar({
      body: 'pip',
      state: 'idle',
      animated: true,
    });
    const svgEl = el.shadowRoot!.querySelector('svg')!;
    expect(svgEl.getAttribute('data-state')).toBe('idle');

    // idle -> active starts immediately
    el.state = 'active';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('active');
    expect(svgEl.classList.contains('state-active')).toBe(true);

    // Immediate active -> idle goes through the pending transition (held until shift completes)
    el.state = 'idle';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('active');
    expect(svgEl.classList.contains('state-active')).toBe(true);

    // Completing avatar-shift commits idle
    dispatchAnim(svgEl, 'animationiteration', 'avatar-shift');
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('idle');
    expect(svgEl.classList.contains('state-idle')).toBe(true);
  });

  it('applies only the latest pending state on rapid mid-loop changes and cancels on return to current state', async () => {
    const dispatchAnim = (svgEl: SVGSVGElement, type: string, animationName: string): void => {
      const ev = new Event(type, { bubbles: true }) as Event & { animationName: string };
      ev.animationName = animationName;
      svgEl.dispatchEvent(ev);
    };

    const el = await mountAvatar({
      body: 'fin',
      state: 'active',
      animated: true,
      phaseSeed: 'agent-latest-1',
    });
    const svgEl = el.shadowRoot!.querySelector('svg')!;

    // Rapid changes within one loop: latest state wins
    el.state = 'idle';
    await el.updateComplete;
    el.state = 'waiting';
    await el.updateComplete;
    el.state = 'error';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('active');

    // Returning to current state cancels pending change
    el.state = 'active';
    await el.updateComplete;
    dispatchAnim(svgEl, 'animationiteration', 'avatar-shift');
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('active');

    // Subsequent rapid changes apply only the latest at boundary
    el.state = 'idle';
    await el.updateComplete;
    el.state = 'suspended';
    await el.updateComplete;
    dispatchAnim(svgEl, 'animationiteration', 'avatar-shift');
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('suspended');
    expect(svgEl.classList.contains('state-suspended')).toBe(true);
  });

  it('completes a pending state change within one loop period via fallback timer without extending on overwrites', async () => {
    vi.useFakeTimers();
    try {
      const el = await mountAvatar({
        body: 'pip',
        state: 'active',
        animated: true,
        phaseSeed: 'agent-fallback-1',
      });
      const svgEl = el.shadowRoot!.querySelector('svg')!;

      el.state = 'idle';
      await el.updateComplete;
      expect(svgEl.getAttribute('data-state')).toBe('active');

      // Overwrite pending state halfway through — timer must not reset
      vi.advanceTimersByTime(1500);
      el.state = 'waiting';
      await el.updateComplete;
      expect(svgEl.getAttribute('data-state')).toBe('active');

      // Remaining 1000ms completes the 2500ms period and applies latest ('waiting')
      vi.advanceTimersByTime(1000);
      await el.updateComplete;
      expect(svgEl.getAttribute('data-state')).toBe('waiting');
    } finally {
      vi.useRealTimers();
    }
  });

  it('applies state changes immediately under reduced motion, offscreen, or static, flushing any pending change', async () => {
    const listenerHolder: { fn: ((event: MediaQueryListEvent) => void) | null } = { fn: null };
    const mql = {
      matches: false,
      media: '(prefers-reduced-motion: reduce)',
      addEventListener: vi.fn((_type: string, fn: (event: MediaQueryListEvent) => void) => {
        listenerHolder.fn = fn;
      }),
      removeEventListener: vi.fn(),
    };
    vi.spyOn(window, 'matchMedia').mockReturnValue(mql as unknown as MediaQueryList);

    const observerHolder: { cb: IntersectionObserverCallback | null } = { cb: null };
    class MockObserver {
      constructor(cb: IntersectionObserverCallback) {
        observerHolder.cb = cb;
      }
      observe = vi.fn();
      unobserve = vi.fn();
      disconnect = vi.fn();
    }
    vi.stubGlobal('IntersectionObserver', MockObserver);

    const el = await mountAvatar({ body: 'pip', state: 'active', animated: true });
    const svgEl = el.shadowRoot!.querySelector('svg')!;

    // Hold a pending change, then go offscreen -> must flush immediately
    el.state = 'idle';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('active');

    observerHolder.cb?.(
      [{ target: el, isIntersecting: false } as unknown as IntersectionObserverEntry],
      {} as IntersectionObserver
    );
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('idle');

    // Changes while offscreen apply immediately
    el.state = 'waiting';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('waiting');

    // Return onscreen, hold change, then enable reduced motion -> flushes immediately
    observerHolder.cb?.(
      [{ target: el, isIntersecting: true } as unknown as IntersectionObserverEntry],
      {} as IntersectionObserver
    );
    await el.updateComplete;

    el.state = 'error';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('waiting');

    listenerHolder.fn?.({ matches: true } as MediaQueryListEvent);
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('error');

    // Re-enable motion, start active, hold idle, then switch to static -> applies immediately
    listenerHolder.fn?.({ matches: false } as MediaQueryListEvent);
    await el.updateComplete;
    el.state = 'static';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('static');
    el.state = 'active';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('active');
    el.state = 'idle';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('active');
    el.state = 'static';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('static');

    el.remove();
    vi.unstubAllGlobals();
  });

  it('reconciles renderedState with state when disconnected and reconnected while a transition is pending', async () => {
    const el = await mountAvatar({ body: 'pip', state: 'active', animated: true });
    const svgEl = el.shadowRoot!.querySelector('svg')!;

    // Hold a pending active -> idle transition.
    el.state = 'idle';
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('active');

    // Disconnect and reconnect without changing el.state -> must render 'idle', not stay stuck on 'active'.
    el.remove();
    document.body.appendChild(el);
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('idle');
    expect(svgEl.classList.contains('state-idle')).toBe(true);

    // Also reconcile if state is mutated while disconnected and then reconnected.
    el.remove();
    el.state = 'waiting';
    document.body.appendChild(el);
    await el.updateComplete;
    expect(svgEl.getAttribute('data-state')).toBe('waiting');
    expect(svgEl.classList.contains('state-waiting')).toBe(true);
  });

  it('applies decorative aria-hidden by default and role="img" with aria-label when standalone', async () => {
    const dec = await mountAvatar({ body: 'pip' });
    const decSvg = dec.shadowRoot?.querySelector('svg');
    expect(decSvg?.getAttribute('aria-hidden')).toBe('true');
    expect(decSvg?.getAttribute('role')).toBeNull();
    expect(decSvg?.getAttribute('aria-label')).toBeNull();

    const standalone = await mountAvatar({
      body: 'rotor',
      decorative: false,
      label: 'Builder agent portrait',
    });
    const imgSvg = standalone.shadowRoot?.querySelector('svg');
    expect(imgSvg?.getAttribute('aria-hidden')).toBeNull();
    expect(imgSvg?.getAttribute('role')).toBe('img');
    expect(imgSvg?.getAttribute('aria-label')).toBe('Builder agent portrait');

    standalone.label = '';
    await standalone.updateComplete;
    expect(imgSvg?.getAttribute('aria-label')).toBe('Rotor avatar');
  });

  it('renders distinct static state poses with animated=false and zero motion loops', async () => {
    const idle = await mountAvatar({ body: 'pip', state: 'idle', animated: false });
    const idleSvg = idle.shadowRoot!.querySelector('svg')!;
    expect(idleSvg.classList.contains('motion-static')).toBe(true);
    expect(idleSvg.classList.contains('motion-enabled')).toBe(false);
    expect(idleSvg.getAttribute('data-state')).toBe('idle');
    expect(idleSvg.querySelector('.character')?.getAttribute('transform')).toBeNull();
    expect(idleSvg.querySelector('[data-layer="status-error"]')).toBeNull();
    const idleEyeHeight = Number(idleSvg.querySelector('.eye rect')?.getAttribute('height'));

    const staticEl = await mountAvatar({ body: 'pip', state: 'static', animated: false });
    const staticSvg = staticEl.shadowRoot!.querySelector('svg')!;
    expect(staticSvg.classList.contains('motion-static')).toBe(true);
    expect(staticSvg.querySelector('.character')?.getAttribute('transform')).toBeNull();
    expect(Number(staticSvg.querySelector('.eye rect')?.getAttribute('height'))).toBe(
      idleEyeHeight
    );

    const active = await mountAvatar({ body: 'pip', state: 'active', animated: false });
    const activeSvg = active.shadowRoot!.querySelector('svg')!;
    expect(activeSvg.classList.contains('motion-static')).toBe(true);
    expect(activeSvg.classList.contains('motion-enabled')).toBe(false);
    expect(activeSvg.querySelector('.character')?.getAttribute('transform')).toBeNull();
    expect(Number(activeSvg.querySelector('.eye rect')?.getAttribute('height'))).toBeGreaterThan(
      idleEyeHeight
    );

    const suspended = await mountAvatar({ body: 'pip', state: 'suspended', animated: false });
    const suspSvg = suspended.shadowRoot!.querySelector('svg')!;
    expect(suspSvg.classList.contains('motion-static')).toBe(true);
    expect(suspSvg.querySelectorAll('.eye path')).toHaveLength(2);
    expect(suspSvg.querySelector('.eye rect')).toBeNull();
    expect(suspSvg.querySelector('.character')?.getAttribute('transform')).toBeNull();

    const err = await mountAvatar({ body: 'pip', state: 'error', animated: false });
    const errSvg = err.shadowRoot!.querySelector('svg')!;
    expect(errSvg.classList.contains('motion-static')).toBe(true);
    expect(errSvg.querySelector('[data-layer="status-error"]')).not.toBeNull();
    expect(errSvg.querySelector('[data-layer="eyes"] > path')?.getAttribute('d')).toContain('h10');
    expect(errSvg.querySelector('.character')?.getAttribute('transform')).toBeNull();

    const waiting = await mountAvatar({
      body: 'rotor',
      placement: 'hero',
      size: 88,
      state: 'waiting',
      animated: false,
    });
    const waitSvg = waiting.shadowRoot!.querySelector('svg')!;
    expect(waitSvg.classList.contains('motion-static')).toBe(true);
    expect(waitSvg.classList.contains('motion-enabled')).toBe(false);
    expect(waitSvg.getAttribute('viewBox')).toBe('0 0 100 100');
    expect(waitSvg.querySelector('.character')?.getAttribute('transform')).toBe('rotate(-6 50 50)');

    // Enabling motion removes the static SVG tilt so the CSS waiting loop runs cleanly
    waiting.animated = true;
    await waiting.updateComplete;
    expect(waitSvg.classList.contains('motion-enabled')).toBe(true);
    expect(waitSvg.querySelector('.character')?.getAttribute('transform')).toBeNull();
  });

  it('applies the static waiting head tilt under prefers-reduced-motion: reduce even when animated=true', async () => {
    const mql = {
      matches: true,
      media: '(prefers-reduced-motion: reduce)',
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    };
    vi.spyOn(window, 'matchMedia').mockReturnValue(mql as unknown as MediaQueryList);

    const waiting = await mountAvatar({ body: 'pip', state: 'waiting', animated: true });
    const waitSvg = waiting.shadowRoot!.querySelector('svg')!;
    expect(waitSvg.classList.contains('motion-static')).toBe(true);
    expect(waitSvg.classList.contains('motion-enabled')).toBe(false);
    expect(waitSvg.querySelector('.character')?.getAttribute('transform')).toBe('rotate(-6 50 50)');
  });

  it('resolves live agent avatar states for static placements via resolveAgentAvatarState', () => {
    expect(resolveAgentAvatarState(undefined)).toBe('static');
    expect(resolveAgentAvatarState(null)).toBe('static');
    expect(resolveAgentAvatarState({ phase: '', activity: '' })).toBe('static');

    expect(resolveAgentAvatarState({ phase: 'error', activity: 'executing' })).toBe('error');
    expect(resolveAgentAvatarState({ phase: 'running', activity: 'harness_error' })).toBe('error');
    expect(resolveAgentAvatarState({ phase: 'stopped', activity: 'crashed' })).toBe('error');
    expect(resolveAgentAvatarState({ phase: 'running', activity: 'stalled' })).toBe('error');

    expect(resolveAgentAvatarState({ phase: 'suspended', activity: 'idle' })).toBe('suspended');
    expect(resolveAgentAvatarState({ phase: 'suspended', activity: 'waiting_for_input' })).toBe(
      'suspended'
    );

    expect(resolveAgentAvatarState({ phase: 'running', activity: 'waiting_for_input' })).toBe(
      'waiting'
    );
    expect(resolveAgentAvatarState({ phase: 'running', activity: 'blocked' })).toBe('waiting');

    expect(resolveAgentAvatarState({ phase: 'running', activity: 'working' })).toBe('active');
    expect(resolveAgentAvatarState({ phase: 'running', activity: 'thinking' })).toBe('active');
    expect(resolveAgentAvatarState({ phase: 'running', activity: 'executing' })).toBe('active');
    expect(resolveAgentAvatarState({ phase: 'running', activity: 'initializing' })).toBe('active');
    expect(resolveAgentAvatarState({ phase: 'starting', activity: '' })).toBe('active');

    expect(resolveAgentAvatarState({ phase: 'running', activity: 'idle' })).toBe('idle');
    expect(resolveAgentAvatarState({ phase: 'running', activity: '' })).toBe('idle');

    expect(resolveAgentAvatarState({ phase: 'running', activity: 'completed' })).toBe('static');
    expect(resolveAgentAvatarState({ phase: 'stopped', activity: 'completed' })).toBe('static');
    expect(resolveAgentAvatarState({ phase: 'stopped', activity: 'waiting_for_input' })).toBe(
      'static'
    );
    expect(resolveAgentAvatarState({ phase: 'created', activity: '' })).toBe('static');

    // Animated mode matches the rail burst contract: idle at rest, active only during burst
    expect(
      resolveAgentAvatarState(
        { phase: 'running', activity: 'executing' },
        { animated: true, isActivityBurst: false }
      )
    ).toBe('idle');
    expect(
      resolveAgentAvatarState(
        { phase: 'running', activity: 'executing' },
        { animated: true, isActivityBurst: true }
      )
    ).toBe('active');
    expect(
      resolveAgentAvatarState(
        { phase: 'running', activity: 'waiting_for_input' },
        { animated: true, isActivityBurst: true }
      )
    ).toBe('waiting');
    expect(
      resolveAgentAvatarState(
        { phase: 'suspended', activity: 'idle' },
        { animated: true, isActivityBurst: true }
      )
    ).toBe('suspended');

    expect(isTerminalAvatarBurstState({ phase: 'running', activity: 'executing' })).toBe(false);
    expect(isTerminalAvatarBurstState({ phase: 'running', activity: 'thinking' })).toBe(false);
    expect(isTerminalAvatarBurstState({ phase: 'running', activity: 'idle' })).toBe(true);
    expect(isTerminalAvatarBurstState({ phase: 'running', activity: 'waiting_for_input' })).toBe(
      true
    );
    expect(isTerminalAvatarBurstState({ phase: 'suspended', activity: 'executing' })).toBe(true);
  });
});
