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
 * Shared Lit/SVG agent avatar renderer (`<scion-agent-avatar>`).
 *
 * Renders declarative vector avatar definitions (starting with the Pocket Bots
 * family) in both `flat` and `shaded` variants from the same named-layer
 * geometry, with instance-scoped SVG gradient IDs, compact detail omission,
 * six rail states, per-body character-specific active gestures, reduced-motion
 * gating, and offscreen animation suspension.
 */

import {
  LitElement,
  html,
  svg,
  css,
  nothing,
  type PropertyValues,
  type SVGTemplateResult,
} from 'lit';
import { customElement, property, state as litState } from 'lit/decorators.js';

import { getPocketBotBody } from './pocket-bots.js';
import { computePhaseOffset } from './phase-offset.js';
import {
  getPocketBotFinish,
  POCKET_BOT_FINISHES,
  POCKET_BOT_MATERIALS,
} from './pocket-bots-palettes.js';
import {
  compileAvatarPackManifest,
  ensureAvatarCatalogLoaded,
  getCompiledAvatarPack,
  subscribeAvatarCatalog,
  type AvatarPackManifest,
} from './manifest.js';
import type {
  AvatarFinishPalette,
  AvatarPlacement,
  AvatarRailState,
  AvatarVariant,
  PaintRef,
  PocketBotBodyDefinition,
  SvgPrimitive,
} from './types.js';

let nextAvatarInstanceId = 0;

interface PrimaryLoopSpec {
  readonly name: string;
  readonly periodSeconds: number;
  readonly periodMs: number;
}

/**
 * Primary (longest-period) CSS animation for each animated rail state.
 * State changes arriving mid-loop are held until this animation completes its
 * current iteration back at the neutral, centered pose.
 */
const PRIMARY_LOOP_ANIMATION: Partial<Record<AvatarRailState, PrimaryLoopSpec>> = {
  idle: { name: 'avatar-breathe', periodSeconds: 5.2, periodMs: 5200 },
  active: { name: 'avatar-shift', periodSeconds: 2.5, periodMs: 2500 },
  suspended: { name: 'avatar-rest', periodSeconds: 4, periodMs: 4000 },
  waiting: { name: 'avatar-tilt', periodSeconds: 3.2, periodMs: 3200 },
  error: { name: 'avatar-nudge', periodSeconds: 3.6, periodMs: 3600 },
};

/**
 * Shared module-level IntersectionObserver so scrolling a large roster of
 * animated avatars creates a single observer rather than one per instance.
 */
type ViewportCallback = (inViewport: boolean) => void;
let sharedViewportObserver: IntersectionObserver | null = null;
const viewportCallbacks = new WeakMap<Element, ViewportCallback>();
let observedAvatarCount = 0;

function observeAvatarViewport(el: Element, cb: ViewportCallback): void {
  if (typeof IntersectionObserver === 'undefined') {
    return;
  }
  if (!sharedViewportObserver) {
    sharedViewportObserver = new IntersectionObserver((entries) => {
      for (const entry of entries) {
        const listener = viewportCallbacks.get(entry.target);
        if (listener) {
          listener(entry.isIntersecting);
        }
      }
    });
  }
  if (!viewportCallbacks.has(el)) {
    observedAvatarCount++;
  }
  viewportCallbacks.set(el, cb);
  sharedViewportObserver.observe(el);
}

function unobserveAvatarViewport(el: Element): void {
  if (!viewportCallbacks.has(el)) {
    return;
  }
  viewportCallbacks.delete(el);
  observedAvatarCount = Math.max(0, observedAvatarCount - 1);
  if (sharedViewportObserver) {
    sharedViewportObserver.unobserve(el);
    if (observedAvatarCount === 0) {
      sharedViewportObserver.disconnect();
      sharedViewportObserver = null;
    }
  }
}

/**
 * Resolve the effective rendering variant from an explicit `variant` prop or
 * the semantic `placement`.
 */
export function resolveAvatarVariant(
  variant: AvatarVariant | '',
  placement: AvatarPlacement
): AvatarVariant {
  if (variant === 'flat' || variant === 'shaded') {
    return variant;
  }
  return placement === 'hero' || placement === 'conversation' ? 'shaded' : 'flat';
}

/**
 * Normalize an arbitrary size prop into a positive integer pixel dimension.
 */
function normalizeSize(size: number): number {
  if (!Number.isFinite(size) || size <= 0) {
    return 28;
  }
  return Math.round(size);
}

@customElement('scion-agent-avatar')
export class ScionAgentAvatar extends LitElement {
  /** Avatar family identifier (built-in `'pocket-bots'` or any installed pack ID). */
  @property({ type: String })
  family = 'pocket-bots';

  /** Optional pinned pack content version (e.g. `'1'`, `'1.0.0'`). */
  @property({ type: String })
  version = '';

  /**
   * Optional inline declarative pack manifest (used for staging/template
   * preview before installation). Validated and compiled on the fly.
   */
  @property({ attribute: false })
  manifest: unknown = null;

  /** Body identifier within the family (e.g. `'pip'`, `'fin'`, `'rotor'`). */
  @property({ type: String })
  body = 'pip';

  /**
   * Finish palette identifier (e.g. `'jade'`, `'copper'`, or custom pack palette ID).
   * Defaults to the body's curated default finish when empty or invalid.
   */
  @property({ type: String })
  finish = '';

  /**
   * Explicit rendering variant (`'flat'` | `'shaded'`). When omitted, derived
   * from `placement` (`hero` / `conversation` → `shaded`; all others → `flat`).
   */
  @property({ type: String })
  variant: AvatarVariant | '' = '';

  /** Semantic UI placement driving default variant and compact detail omission. */
  @property({ type: String })
  placement: AvatarPlacement = 'rail';

  /** Rendered width and height in CSS pixels (e.g. 16, 20, 24, 28, 35, 36, 40, 56, 88). */
  @property({ type: Number })
  size = 28;

  /**
   * Rail/activity state controlling posture, expression, error badge, and
   * motion loop when `animated` is true.
   */
  @property({ type: String })
  state: AvatarRailState = 'static';

  /**
   * Enables state motion loops. Defaults to `false` (static). Even when true,
   * motion is suppressed under `prefers-reduced-motion: reduce`, in `static`
   * state, or while offscreen.
   */
  @property({ type: Boolean })
  animated = false;

  /**
   * Deterministic seed (typically the immutable agent ID) used to offset idle
   * blinking and motion phase so sibling avatars move independently.
   */
  @property({ type: String, attribute: 'phase-seed' })
  phaseSeed = '';

  /**
   * When true (default, e.g. beside a visible agent name), the SVG is marked
   * `aria-hidden="true"`. Set `decorative=${false}` for standalone portraits
   * to expose `role="img"` and `aria-label`.
   */
  @property({ type: Boolean })
  decorative = true;

  /** Accessible label used when `decorative` is false. */
  @property({ type: String })
  label = '';

  @litState()
  private reducedMotion = false;

  @litState()
  private inViewport = true;

  @litState()
  private renderedState: AvatarRailState = 'static';

  /** Unique per-instance prefix so `<linearGradient>` IDs never collide on a page. */
  private readonly instanceId = `scion-av-${++nextAvatarInstanceId}`;

  private mediaQuery: MediaQueryList | null = null;
  private viewportObserved = false;
  private unsubscribeCatalog: (() => void) | null = null;
  private hasInitializedState = false;
  private pendingState: AvatarRailState | null = null;
  private loopActive = false;
  private hasTransitionedFromLoop = false;
  private fallbackTimer: ReturnType<typeof setTimeout> | null = null;

  private readonly handleReducedMotionChange = (event: MediaQueryListEvent): void => {
    this.reducedMotion = event.matches;
  };

  private readonly handleViewportChange = (isIntersecting: boolean): void => {
    this.inViewport = isIntersecting;
  };

  private clearPendingTransition(): void {
    this.pendingState = null;
    if (this.fallbackTimer !== null) {
      clearTimeout(this.fallbackTimer);
      this.fallbackTimer = null;
    }
  }

  private commitPendingState(): void {
    if (this.pendingState === null) {
      return;
    }
    const nextState = this.pendingState;
    this.clearPendingTransition();
    this.renderedState = nextState;
    this.hasTransitionedFromLoop = nextState !== 'static';
    this.loopActive = false;
  }

  private readonly handleAnimationStart = (event: AnimationEvent): void => {
    const primary = PRIMARY_LOOP_ANIMATION[this.renderedState];
    if (primary && event.animationName === primary.name) {
      this.loopActive = true;
    }
  };

  private readonly handleAnimationIteration = (event: AnimationEvent): void => {
    const primary = PRIMARY_LOOP_ANIMATION[this.renderedState];
    if (!primary || event.animationName !== primary.name) {
      return;
    }
    if (this.pendingState !== null) {
      this.commitPendingState();
    }
  };

  private syncViewportObserver(): void {
    if (this.animated && this.isConnected) {
      if (!this.viewportObserved) {
        observeAvatarViewport(this, this.handleViewportChange);
        this.viewportObserved = true;
      }
    } else if (this.viewportObserved) {
      unobserveAvatarViewport(this);
      this.viewportObserved = false;
      this.inViewport = true;
    }
  }

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
      this.mediaQuery = window.matchMedia('(prefers-reduced-motion: reduce)');
      this.reducedMotion = this.mediaQuery.matches;
      this.mediaQuery.addEventListener?.('change', this.handleReducedMotionChange);
    }
    this.unsubscribeCatalog = subscribeAvatarCatalog(() => {
      if (this.family !== 'pocket-bots' && !this.manifest) {
        this.requestUpdate();
      }
    });
    if (this.family !== 'pocket-bots' && !this.manifest) {
      void ensureAvatarCatalogLoaded();
    }
    this.syncViewportObserver();
  }

  protected override willUpdate(changedProperties: PropertyValues<this>): void {
    if (!this.hasInitializedState) {
      this.hasInitializedState = true;
      this.renderedState = this.state;
      return;
    }

    const motionStopped = !this.animated || this.reducedMotion || this.renderedState === 'static';
    if (motionStopped) {
      this.clearPendingTransition();
      this.loopActive = false;
      this.hasTransitionedFromLoop = false;
      if (this.renderedState !== this.state) {
        this.renderedState = this.state;
      }
      return;
    }

    if (!this.inViewport) {
      this.clearPendingTransition();
      if (this.renderedState !== this.state) {
        this.renderedState = this.state;
        this.loopActive = false;
        this.hasTransitionedFromLoop = false;
      }
      return;
    }

    if (changedProperties.has('state')) {
      if (this.state === this.renderedState) {
        this.clearPendingTransition();
        return;
      }

      const primary = PRIMARY_LOOP_ANIMATION[this.renderedState];
      if (!primary || !this.loopActive) {
        this.clearPendingTransition();
        this.renderedState = this.state;
        this.loopActive = false;
        this.hasTransitionedFromLoop = false;
        return;
      }

      this.pendingState = this.state;
      if (this.fallbackTimer === null) {
        this.fallbackTimer = setTimeout(() => {
          this.fallbackTimer = null;
          this.commitPendingState();
        }, primary.periodMs);
      }
    }
  }

  protected override updated(changedProperties: PropertyValues<this>): void {
    if (changedProperties.has('animated')) {
      this.syncViewportObserver();
    }
    if (changedProperties.has('family') && this.family !== 'pocket-bots' && !this.manifest) {
      void ensureAvatarCatalogLoaded();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.clearPendingTransition();
    this.loopActive = false;
    if (this.mediaQuery) {
      this.mediaQuery.removeEventListener?.('change', this.handleReducedMotionChange);
      this.mediaQuery = null;
    }
    if (this.unsubscribeCatalog) {
      this.unsubscribeCatalog();
      this.unsubscribeCatalog = null;
    }
    if (this.viewportObserved) {
      unobserveAvatarViewport(this);
      this.viewportObserved = false;
      this.inViewport = true;
    }
  }

  static override styles = css`
    :host {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      flex-shrink: 0;
      background: transparent;
      line-height: 0;
      vertical-align: middle;
    }

    .avatar {
      display: block;
      flex: none;
      overflow: hidden;
      background: transparent;
    }

    .avatar .slide,
    .avatar .character,
    .avatar .eye {
      transform-box: fill-box;
      transform-origin: center;
    }

    /* Idle: light breathing and brief blink every 5.2s */
    .avatar.motion-enabled.state-idle .character {
      animation: avatar-breathe 5.2s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-idle .eye {
      animation: avatar-blink 5.2s linear var(--avatar-phase, 0s) infinite;
    }

    /* Active: 2 Hz bounce over 0.4 Hz slide (5 bounces per 2.5s round trip) + glance */
    .avatar.motion-enabled.state-active .slide {
      animation: avatar-shift 2.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .character {
      animation: avatar-bounce 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .eye {
      animation: avatar-glance 2.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    /* Suspended: closed eyes + slow 4s breath */
    .avatar.motion-enabled.state-suspended .character {
      transform-origin: center bottom;
      animation: avatar-rest 4s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    /* Waiting: head tilt 9deg each way over 3.2s */
    .avatar.motion-enabled.state-waiting .character {
      animation: avatar-tilt 3.2s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    /* Error: steady exclamation mark + brief double nudge every 3.6s */
    .avatar.motion-enabled.state-error .character {
      animation: avatar-nudge 3.6s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    /* Character-specific active gestures (only active while state === 'active' and motion enabled) */
    .avatar.motion-enabled.state-active .gesture-antenna-flex {
      animation: gesture-antenna-flex 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-cap-bob {
      animation: gesture-cap-bob 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-feeler-wiggle {
      animation: gesture-feeler-wiggle 1.25s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-ear-pop {
      animation: gesture-ear-pop 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-antenna-whip {
      animation: gesture-antenna-whip 1.25s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-bell-swing {
      animation: gesture-bell-swing 1.25s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-fins-fan {
      animation: gesture-fins-fan 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-dish-ping {
      animation: gesture-dish-ping 1.25s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-thruster-flare {
      animation: gesture-thruster-flare 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-crest-pulse {
      animation: gesture-crest-pulse 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-ear-tilt {
      animation: gesture-ear-tilt 1.25s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-handle-rock {
      animation: gesture-handle-rock 1.25s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-beacon-glow {
      animation: gesture-beacon-glow 1.25s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-ear-perk {
      animation: gesture-ear-perk 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-brim-nod {
      animation: gesture-brim-nod 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-rotor-spin {
      animation: gesture-rotor-spin 1.25s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-tail-flutter {
      animation: gesture-tail-flutter 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-boom-bounce {
      animation: gesture-boom-bounce 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-periscope-bob {
      animation: gesture-periscope-bob 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    .avatar.motion-enabled.state-active .gesture-claw-snip {
      animation: gesture-claw-snip 0.5s ease-in-out var(--avatar-phase, 0s) infinite;
    }

    /* Suspend animations when offscreen */
    .avatar.offscreen * {
      animation-play-state: paused !important;
    }

    @keyframes avatar-breathe {
      0%,
      100% {
        transform: translateY(0);
      }
      45% {
        transform: translateY(-2px) scale(1.025);
      }
    }

    @keyframes avatar-blink {
      0%,
      9%,
      13%,
      100% {
        transform: scaleY(1);
      }
      11% {
        transform: scaleY(0.12);
      }
    }

    @keyframes avatar-shift {
      0%,
      100% {
        transform: translateX(0);
      }
      25% {
        transform: translateX(-8px);
      }
      75% {
        transform: translateX(8px);
      }
    }

    @keyframes avatar-bounce {
      0%,
      100% {
        transform: translateY(0);
      }
      25% {
        transform: translateY(1px);
      }
      65% {
        transform: translateY(-3px);
      }
    }

    @keyframes avatar-glance {
      0%,
      100% {
        transform: translate(0, 0);
      }
      25% {
        transform: translate(-3px, -1px);
      }
      75% {
        transform: translate(3px, -1px);
      }
    }

    @keyframes avatar-rest {
      0%,
      100% {
        transform: scaleY(1);
      }
      50% {
        transform: scaleY(0.94);
      }
    }

    @keyframes avatar-tilt {
      0%,
      100% {
        transform: rotate(0deg);
      }
      22%,
      34% {
        transform: rotate(-9deg);
      }
      66%,
      78% {
        transform: rotate(9deg);
      }
    }

    @keyframes avatar-nudge {
      0%,
      16%,
      100% {
        transform: none;
      }
      4%,
      12% {
        transform: translateX(-4px);
      }
      8% {
        transform: translateX(4px);
      }
    }

    /* Character-specific gesture keyframes (bounded within avatar margins) */
    @keyframes gesture-antenna-flex {
      0%,
      100% {
        transform: rotate(0deg) scaleY(1);
      }
      25% {
        transform: rotate(-8deg) scaleY(0.94);
      }
      75% {
        transform: rotate(8deg) scaleY(1.04);
      }
    }

    @keyframes gesture-cap-bob {
      0%,
      100% {
        transform: translateY(0);
      }
      50% {
        transform: translateY(-2.4px);
      }
    }

    @keyframes gesture-feeler-wiggle {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(-7deg);
      }
      75% {
        transform: rotate(7deg);
      }
    }

    @keyframes gesture-ear-pop {
      0%,
      100% {
        transform: translateX(0);
      }
      50% {
        transform: translateX(-2px);
      }
    }

    @keyframes gesture-antenna-whip {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(-9deg);
      }
      75% {
        transform: rotate(7deg);
      }
    }

    @keyframes gesture-bell-swing {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(-10deg);
      }
      75% {
        transform: rotate(10deg);
      }
    }

    @keyframes gesture-fins-fan {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(4deg);
      }
      75% {
        transform: rotate(-9deg);
      }
    }

    @keyframes gesture-dish-ping {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(-8deg);
      }
      75% {
        transform: rotate(8deg);
      }
    }

    @keyframes gesture-thruster-flare {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(3deg);
      }
      75% {
        transform: rotate(-7deg);
      }
    }

    @keyframes gesture-crest-pulse {
      0%,
      100% {
        transform: translateY(0) scale(1);
      }
      50% {
        transform: translateY(-1.5px) scale(1.03);
      }
    }

    @keyframes gesture-ear-tilt {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(-6deg);
      }
      75% {
        transform: rotate(6deg);
      }
    }

    @keyframes gesture-handle-rock {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(-5deg);
      }
      75% {
        transform: rotate(5deg);
      }
    }

    @keyframes gesture-beacon-glow {
      0%,
      100% {
        transform: scale(1);
        opacity: 1;
      }
      25% {
        transform: scale(0.95);
        opacity: 0.9;
      }
      75% {
        transform: scale(1.12);
        opacity: 1;
      }
    }

    @keyframes gesture-ear-perk {
      0%,
      100% {
        transform: translateY(0) rotate(0deg);
      }
      50% {
        transform: translateY(-1.8px) rotate(-4deg);
      }
    }

    @keyframes gesture-brim-nod {
      0%,
      100% {
        transform: translateY(0);
      }
      50% {
        transform: translateY(1.6px);
      }
    }

    @keyframes gesture-rotor-spin {
      0% {
        transform: scaleX(1);
      }
      18% {
        transform: scaleX(0.18);
      }
      36% {
        transform: scaleX(1);
      }
      54% {
        transform: scaleX(0.24);
      }
      74% {
        transform: scaleX(0.94);
      }
      100% {
        transform: scaleX(1);
      }
    }

    @keyframes gesture-tail-flutter {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(3deg);
      }
      75% {
        transform: rotate(-7deg);
      }
    }

    @keyframes gesture-boom-bounce {
      0%,
      100% {
        transform: rotate(0deg);
      }
      50% {
        transform: rotate(-6deg);
      }
    }

    @keyframes gesture-periscope-bob {
      0%,
      100% {
        transform: translateY(0);
      }
      50% {
        transform: translateY(-2.2px);
      }
    }

    @keyframes gesture-claw-snip {
      0%,
      100% {
        transform: rotate(0deg);
      }
      25% {
        transform: rotate(4deg);
      }
      75% {
        transform: rotate(-9deg);
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .avatar * {
        animation: none !important;
      }

      .avatar.motion-enabled.state-waiting .character {
        transform: rotate(-6deg);
      }
    }
  `;

  private resolvePaint(
    ref: PaintRef | 'none',
    palette: AvatarFinishPalette,
    shaded: boolean
  ): string {
    if (ref === 'none') {
      return 'none';
    }
    switch (ref) {
      case '@case':
        return shaded ? `url(#${this.instanceId}-case)` : palette.enamel;
      case '@trim':
        return shaded ? `url(#${this.instanceId}-trim)` : palette.shadow;
      case '@glass':
        return shaded ? `url(#${this.instanceId}-glass)` : POCKET_BOT_MATERIALS.glassFlat;
      case '@light':
        return shaded ? `url(#${this.instanceId}-light)` : POCKET_BOT_MATERIALS.lightScreenFlat;
      case '@lamp':
        return shaded ? `url(#${this.instanceId}-lamp)` : POCKET_BOT_MATERIALS.lampFlat;
      case 'light':
        return palette.light;
      case 'enamel':
        return palette.enamel;
      case 'shadow':
        return palette.shadow;
      case 'rim':
        return palette.rim;
      case 'eyes':
        return palette.eyes;
      case 'metal':
        return POCKET_BOT_MATERIALS.metal;
      case 'lamp':
        return POCKET_BOT_MATERIALS.lampFlat;
      case 'highlight':
        return POCKET_BOT_MATERIALS.highlight;
    }
  }

  private renderGradientDefs(palette: AvatarFinishPalette): SVGTemplateResult {
    const defaultLayers: ReadonlyArray<readonly [string, readonly string[]]> = [
      ['case', [palette.light, palette.enamel, palette.enamel, palette.shadow, palette.rim]],
      ['trim', [palette.enamel, palette.shadow, palette.rim]],
      ['glass', POCKET_BOT_MATERIALS.glassStops],
      ['light', POCKET_BOT_MATERIALS.lightScreenStops],
      ['lamp', POCKET_BOT_MATERIALS.lampStops],
    ];

    return svg`
      <defs>
        ${defaultLayers.map(([key, defaultStops]) => {
          const customStops = palette.gradients?.[key];
          if (customStops && customStops.length >= 2) {
            return svg`
              <linearGradient
                id="${this.instanceId}-${key}"
                x1="0.25"
                y1="0"
                x2="0.6"
                y2="1"
              >
                ${customStops.map(
                  (st) => svg`
                    <stop
                      offset="${st.offset.toFixed(3)}"
                      stop-color="${st.color}"
                      stop-opacity=${st.opacity ?? nothing}
                    />
                  `
                )}
              </linearGradient>
            `;
          }
          const denom = Math.max(1, defaultStops.length - 1);
          return svg`
            <linearGradient
              id="${this.instanceId}-${key}"
              x1="0.25"
              y1="0"
              x2="0.6"
              y2="1"
            >
              ${defaultStops.map(
                (color, idx) => svg`
                  <stop
                    offset="${(idx / denom).toFixed(3)}"
                    stop-color="${color}"
                  />
                `
              )}
            </linearGradient>
          `;
        })}
      </defs>
    `;
  }

  private shouldRenderPrimitive(prim: SvgPrimitive, shaded: boolean, compact: boolean): boolean {
    if (compact && prim.detail) {
      return false;
    }
    if (prim.heroOnly && !shaded) {
      return false;
    }
    if (prim.flatOnly && shaded) {
      return false;
    }
    return true;
  }

  private renderSinglePrimitive(
    prim: SvgPrimitive,
    bodyDef: PocketBotBodyDefinition,
    palette: AvatarFinishPalette,
    shaded: boolean,
    compact: boolean
  ): SVGTemplateResult | typeof nothing {
    if (!this.shouldRenderPrimitive(prim, shaded, compact)) {
      return nothing;
    }

    switch (prim.kind) {
      case 'path':
        return svg`
          <path
            d=${prim.d}
            fill=${this.resolvePaint(prim.fill, palette, shaded)}
            stroke=${prim.stroke ? this.resolvePaint(prim.stroke, palette, shaded) : nothing}
            stroke-width=${prim.strokeWidth ?? nothing}
            opacity=${prim.opacity ?? nothing}
          />
        `;
      case 'rect':
        return svg`
          <rect
            x=${prim.x}
            y=${prim.y}
            width=${prim.width}
            height=${prim.height}
            rx=${prim.rx}
            fill=${this.resolvePaint(prim.fill, palette, shaded)}
            stroke=${prim.stroke ? this.resolvePaint(prim.stroke, palette, shaded) : nothing}
            stroke-width=${prim.strokeWidth ?? nothing}
            opacity=${prim.opacity ?? nothing}
          />
        `;
      case 'circle':
        return svg`
          <circle
            cx=${prim.cx}
            cy=${prim.cy}
            r=${prim.r}
            fill=${this.resolvePaint(prim.fill, palette, shaded)}
            stroke=${prim.stroke ? this.resolvePaint(prim.stroke, palette, shaded) : nothing}
            stroke-width=${prim.strokeWidth ?? nothing}
            opacity=${prim.opacity ?? nothing}
          />
        `;
      case 'line-path':
        return svg`
          <path
            d=${prim.d}
            fill="none"
            stroke=${this.resolvePaint(prim.stroke, palette, shaded)}
            stroke-width=${prim.strokeWidth}
            stroke-linecap="round"
            stroke-linejoin="round"
            opacity=${prim.opacity ?? nothing}
          />
        `;
      case 'mirror': {
        const inner = this.renderPrimitiveList(prim.primitives, bodyDef, palette, shaded, compact);
        const gesture = bodyDef.gesture;
        const wrapHalf = (content: SVGTemplateResult[]): SVGTemplateResult => {
          if (gesture && prim.mirrorPart && prim.mirrorPart === gesture.part) {
            return svg`
              <g
                class="gesture-part gesture-${gesture.preset}"
                data-part=${prim.mirrorPart}
                style="transform-origin: ${gesture.origin}"
              >
                ${content}
              </g>
            `;
          }
          return svg`${content}`;
        };
        return svg`
          ${wrapHalf(inner)}
          <g transform="translate(100 0) scale(-1 1)">
            ${wrapHalf(inner)}
          </g>
        `;
      }
    }
  }

  private renderPrimitiveList(
    primitives: readonly SvgPrimitive[],
    bodyDef: PocketBotBodyDefinition,
    palette: AvatarFinishPalette,
    shaded: boolean,
    compact: boolean
  ): SVGTemplateResult[] {
    const output: SVGTemplateResult[] = [];
    const gesture = bodyDef.gesture;
    let i = 0;
    while (i < primitives.length) {
      const prim = primitives[i];
      if (gesture && prim.part && prim.part === gesture.part) {
        const group: SvgPrimitive[] = [prim];
        let j = i + 1;
        while (j < primitives.length && primitives[j].part === prim.part) {
          group.push(primitives[j]);
          j++;
        }
        const rendered = group
          .map((item) => this.renderSinglePrimitive(item, bodyDef, palette, shaded, compact))
          .filter((item): item is SVGTemplateResult => item !== nothing);
        if (rendered.length > 0) {
          output.push(svg`
            <g
              class="gesture-part gesture-${gesture.preset}"
              data-part=${prim.part}
              style="transform-origin: ${gesture.origin}"
            >
              ${rendered}
            </g>
          `);
        }
        i = j;
      } else {
        const rendered = this.renderSinglePrimitive(prim, bodyDef, palette, shaded, compact);
        if (rendered !== nothing) {
          output.push(rendered);
        }
        i++;
      }
    }
    return output;
  }

  private renderFaceScreen(
    bodyDef: PocketBotBodyDefinition,
    palette: AvatarFinishPalette,
    shaded: boolean,
    compact: boolean
  ): SVGTemplateResult | typeof nothing {
    if (bodyDef.face.panel === 'none') {
      return nothing;
    }
    const { x, y, width, height, rx } = bodyDef.face;
    const lensPaint = bodyDef.pale ? '@light' : '@glass';

    return svg`
      <g class="layer-face" data-layer="face">
        ${
          shaded
            ? svg`
                <rect
                  x=${x - 1.6}
                  y=${y - 1}
                  width=${width + 3.2}
                  height=${height + 3.1}
                  rx=${rx + 1.5}
                  fill=${palette.light}
                  opacity="0.65"
                />
                <rect
                  x=${x - 1.4}
                  y=${y - 1.8}
                  width=${width + 2.8}
                  height=${height + 2.8}
                  rx=${rx + 1.4}
                  fill=${palette.rim}
                />
              `
            : nothing
        }
        <rect
          x=${x}
          y=${y}
          width=${width}
          height=${height}
          rx=${rx}
          fill=${this.resolvePaint(lensPaint, palette, shaded)}
          stroke=${!shaded && bodyDef.pale ? palette.shadow : nothing}
          stroke-width=${!shaded && bodyDef.pale ? 1 : nothing}
        />
        ${
          shaded && !compact
            ? svg`
                <path
                  d="M${x + 4} ${y + height * 0.48}Q${x + 3} ${y + 3} ${x + rx + 2} ${y + 3}H${x + width * 0.72}L${x + 6} ${y + height * 0.62}Z"
                  fill=${POCKET_BOT_MATERIALS.highlight}
                  opacity="0.12"
                />
                <path
                  d="M${x + 7} ${y + 7}q2 -3 8 -3"
                  fill="none"
                  stroke=${POCKET_BOT_MATERIALS.highlight}
                  stroke-width="1.6"
                  stroke-linecap="round"
                  stroke-linejoin="round"
                  opacity="0.66"
                />
              `
            : nothing
        }
      </g>
    `;
  }

  private renderEyesAndMouth(
    bodyDef: PocketBotBodyDefinition,
    palette: AvatarFinishPalette,
    shaded: boolean,
    compact: boolean
  ): SVGTemplateResult {
    const { y, width, height, pigment } = bodyDef.face;
    const pupil = pigment
      ? this.resolvePaint(pigment, palette, false)
      : bodyDef.pale
        ? palette.rim
        : palette.eyes;
    const ey = y + height * 0.45;
    const mouthY = y + height * 0.73;
    const isAlert = this.renderedState === 'active';
    const isSleeping = this.renderedState === 'suspended';
    const isError = this.renderedState === 'error';

    const renderEye = (side: -1 | 1): SVGTemplateResult => {
      const ex = 50 + side * width * 0.222;
      if (isSleeping) {
        return svg`
          <g class="eye">
            <path
              d="M${ex - 5} ${ey}q5 4.5 10 0"
              fill="none"
              stroke=${pupil}
              stroke-width="3.6"
              stroke-linecap="round"
              stroke-linejoin="round"
            />
          </g>
        `;
      }

      const alertScale = isAlert ? 1.12 : 1;

      switch (bodyDef.expression) {
        case 'square': {
          const h = 9.2 * alertScale;
          return svg`
            <g class="eye">
              <rect x=${ex - 4} y=${ey - h / 2} width="8" height=${h} rx="2" fill=${pupil} />
            </g>
          `;
        }
        case 'smile':
          return svg`
            <g class="eye">
              <path
                d="M${ex - 4} ${ey + 1}q4 ${isAlert ? -8 : -7} 8 0"
                fill="none"
                stroke=${pupil}
                stroke-width="3.4"
                stroke-linecap="round"
                stroke-linejoin="round"
              />
            </g>
          `;
        case 'lens':
          return svg`
            <g class="eye">
              <circle cx=${ex} cy=${ey} r=${isAlert ? 7.1 : 6.7} fill=${pupil} />
              <circle cx=${ex} cy=${ey} r="3.9" fill=${palette.rim} />
              ${
                !compact
                  ? svg`<circle cx=${ex - 1} cy=${ey - 1} r="1.7" fill=${POCKET_BOT_MATERIALS.highlight} />`
                  : nothing
              }
            </g>
          `;
        case 'round':
        default: {
          const h = 10 * alertScale;
          return svg`
            <g class="eye">
              <rect x=${ex - 3.6} y=${ey - h / 2} width="7.2" height=${h} rx="3.6" fill=${pupil} />
              ${
                shaded && !compact
                  ? svg`
                      <circle
                        cx=${ex - 1.1}
                        cy=${ey - 2.3}
                        r="1.25"
                        fill=${POCKET_BOT_MATERIALS.highlight}
                        opacity="0.8"
                      />
                    `
                  : nothing
              }
            </g>
          `;
        }
      }
    };

    const mouth = isError
      ? svg`
          <path
            d="M45 ${mouthY}h10"
            fill="none"
            stroke=${pupil}
            stroke-width="3.1"
            stroke-linecap="round"
            stroke-linejoin="round"
          />
        `
      : svg`
          <path
            d="M45 ${mouthY}q5 4.5 10 0"
            fill="none"
            stroke=${pupil}
            stroke-width="2.6"
            stroke-linecap="round"
            stroke-linejoin="round"
          />
        `;

    return svg`
      <g class="layer-eyes" data-layer="eyes">
        ${renderEye(-1)}
        ${renderEye(1)}
        ${mouth}
      </g>
    `;
  }

  private renderErrorMark(size: number): SVGTemplateResult | typeof nothing {
    if (this.renderedState !== 'error') {
      return nothing;
    }
    const scale = size <= 18 ? 1.4 : size <= 32 ? 1.2 : 1;
    const tx = 100 - 15 * scale;
    const ty = 15 * scale;
    return svg`
      <g
        class="error-mark"
        data-layer="status-error"
        transform="translate(${tx.toFixed(1)} ${ty.toFixed(1)}) scale(${scale})"
      >
        <circle cx="0" cy="0" r="13" fill=${POCKET_BOT_MATERIALS.errorBadgeBg} />
        <path
          d="M0 -7V1"
          fill="none"
          stroke=${POCKET_BOT_MATERIALS.errorBadgeFg}
          stroke-width="4"
          stroke-linecap="round"
          stroke-linejoin="round"
        />
        <circle cx="0" cy="7" r="2.1" fill=${POCKET_BOT_MATERIALS.errorBadgeFg} />
      </g>
    `;
  }

  private resolveDefinition(): {
    familyId: string;
    bodyDef: PocketBotBodyDefinition;
    palette: AvatarFinishPalette;
  } {
    if (this.manifest) {
      const compiled = compileAvatarPackManifest(this.manifest as AvatarPackManifest);
      if (compiled) {
        const bodyDef =
          (this.body && compiled.bodies[this.body]) || compiled.bodies[compiled.bodyIds[0]];
        const palette =
          (this.finish && compiled.palettes[this.finish]) ||
          compiled.palettes[bodyDef.defaultFinish] ||
          compiled.palettes[compiled.paletteIds[0]];
        return { familyId: compiled.packId, bodyDef, palette };
      }
    }
    if (this.family && this.family !== 'pocket-bots') {
      const compiled = getCompiledAvatarPack(this.family, this.version || undefined);
      if (compiled) {
        const bodyDef =
          (this.body && compiled.bodies[this.body]) || compiled.bodies[compiled.bodyIds[0]];
        const palette =
          (this.finish && compiled.palettes[this.finish]) ||
          compiled.palettes[bodyDef.defaultFinish] ||
          compiled.palettes[compiled.paletteIds[0]];
        return { familyId: compiled.packId, bodyDef, palette };
      }
    }
    const bodyDef = getPocketBotBody(this.body);
    const palette =
      getPocketBotFinish(this.finish) ??
      getPocketBotFinish(bodyDef.defaultFinish) ??
      POCKET_BOT_FINISHES.jade;
    return { familyId: 'pocket-bots', bodyDef, palette };
  }

  override render() {
    const { familyId, bodyDef, palette } = this.resolveDefinition();
    const resolvedVariant = resolveAvatarVariant(this.variant, this.placement);
    const shaded = resolvedVariant === 'shaded';
    const safeSize = normalizeSize(this.size);
    const compact = this.placement === 'dense' || safeSize <= 20;

    const activeState = this.renderedState;
    const motionEnabled = this.animated && activeState !== 'static' && !this.reducedMotion;
    const staticWaitingTilt = !motionEnabled && activeState === 'waiting';
    const phaseSeed = this.phaseSeed || `${bodyDef.id}:${palette.id}`;
    const primaryPeriod = PRIMARY_LOOP_ANIMATION[activeState]?.periodSeconds ?? 5.2;
    const phaseSeconds = this.hasTransitionedFromLoop
      ? 0
      : computePhaseOffset(phaseSeed, primaryPeriod);

    const svgClasses = [
      'avatar',
      `state-${activeState}`,
      `variant-${resolvedVariant}`,
      compact ? 'compact' : '',
      motionEnabled ? 'motion-enabled' : 'motion-static',
      motionEnabled && !this.inViewport ? 'offscreen' : '',
    ]
      .filter(Boolean)
      .join(' ');

    const accessibleLabel = this.label || `${bodyDef.name} avatar`;
    // Keep 0 0 100 100 for static placements so 16 px silhouettes keep full size;
    // use a constant padded motion box for rail and conversation placements across
    // all states (including motion off) so activity transitions never cause a size
    // jump and ±8-unit slides never clip.
    const viewBox =
      this.placement === 'rail' || this.placement === 'conversation'
        ? '-8 -8 116 116'
        : '0 0 100 100';

    return html`
      <svg
        class=${svgClasses}
        style="--avatar-phase:${phaseSeconds}s"
        width=${safeSize}
        height=${safeSize}
        viewBox=${viewBox}
        data-family=${familyId}
        data-body=${bodyDef.id}
        data-finish=${palette.id}
        data-variant=${resolvedVariant}
        data-state=${activeState}
        data-gesture=${bodyDef.gesture?.preset ?? 'none'}
        role=${this.decorative ? nothing : 'img'}
        aria-label=${this.decorative ? nothing : accessibleLabel}
        aria-hidden=${this.decorative ? 'true' : nothing}
        @animationstart=${this.handleAnimationStart}
        @animationiteration=${this.handleAnimationIteration}
      >
        ${shaded ? this.renderGradientDefs(palette) : nothing}
        <g class="slide">
          <g class="character" transform=${staticWaitingTilt ? 'rotate(-6 50 50)' : nothing}>
            <g class="layer-back-accessories" data-layer="accessories-back">
              ${this.renderPrimitiveList(
                bodyDef.backAccessories,
                bodyDef,
                palette,
                shaded,
                compact
              )}
            </g>
            <g class="layer-shell" data-layer="shell">
              ${this.renderPrimitiveList(bodyDef.shell, bodyDef, palette, shaded, compact)}
            </g>
            ${this.renderFaceScreen(bodyDef, palette, shaded, compact)}
            ${this.renderEyesAndMouth(bodyDef, palette, shaded, compact)}
            <g class="layer-front-accessories" data-layer="accessories-front">
              ${this.renderPrimitiveList(
                bodyDef.frontAccessories,
                bodyDef,
                palette,
                shaded,
                compact
              )}
            </g>
            ${shaded && bodyDef.heroLayers?.length
              ? svg`
                  <g class="layer-hero" data-layer="hero">
                    ${this.renderPrimitiveList(
                      bodyDef.heroLayers,
                      bodyDef,
                      palette,
                      shaded,
                      compact
                    )}
                  </g>
                `
              : nothing}
          </g>
        </g>
        ${this.renderErrorMark(safeSize)}
      </svg>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-agent-avatar': ScionAgentAvatar;
  }
}
