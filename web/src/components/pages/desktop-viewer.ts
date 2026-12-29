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
 * Authenticated Live Desktop Viewer & Control Surface
 * (`/projects/:projectId/desktops/:desktopId`).
 *
 * Phase 1.2 contract (ptone/scion#12795, ruling a9fb96a9):
 * - Gated on `hub.desktops`: renders `<scion-page-404>` and makes zero API or
 *   WebSocket requests when disabled.
 * - Connects ONLY via the authenticated same-origin Scion WebSocket route
 *   (`/api/v1/desktops/{id}/stream?scion_obs_marker=1`).
 * - Decodes binary RFB 3.8 frames onto `<canvas>` and sends
 *   `POST /api/v1/desktops/{id}/control/ack-observation` STRICTLY AFTER the
 *   exact refresh paired with `scion.observation_marker` is decoded and
 *   painted onto `<canvas>`.
 * - Clearly distinguishes Active operator, Control paused, Transferring,
 *   Disconnected/Unavailable, and Capture unready / gray-screen / stalled
 *   states. Disables blind input client-side as UX while relying on the
 *   authoritative server-side Host Input Gate.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, query, state } from 'lit/decorators.js';

import type { PageData } from '../../shared/types.js';
import { apiFetch } from '../../client/api.js';
import { current, projectTrail, type Named } from '../../client/crumbs.js';
import {
  buildDesktopStreamWebSocketUrl,
  buildProjectDesktopsPath,
  parseProjectDesktopsRoute,
} from '../../client/desktop-routes.js';
import { fullPageUrl, navigateTo } from '../../client/navigation.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import { projectLabelNow } from '../../client/project-label.js';
import {
  DESKTOPS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  isFeatureEnabled,
} from '../../utils/feature-flags.js';
import { showToast } from '../../utils/toast.js';
import '../shared/breadcrumb.js';
import './not-found.js';
import '../desktop/manage-access-dialog.js';
import { isDesktopOwner, isHubAdmin } from '../desktop/delete-access.js';
import {
  classifyDeleteResponse,
  deleteOutcomeMessage,
  isConfirmedDelete,
  lostReplyOutcome,
  masksDesktop,
  offersDeleteRetry,
  type DeleteOutcome,
  type DeleteOutcomeKind,
} from '../desktop/delete-outcome.js';
import { keyboardEventToKeysym } from '../desktop/keysym.js';
import {
  DesktopRfbClient,
  copyRfbRectToRgba,
  type ParsedRfbFrame,
  type RfbConnectionState,
} from '../desktop/rfb-client.js';
import {
  formatActiveOperatorName,
  formatDesktopRole,
  formatPrincipalDisplayName,
  type AckObservationPayload,
  type DesktopApiErrorBody,
  type DesktopControlRequest,
  type DesktopParticipant,
  type DesktopSummary,
  type ObservationMarker,
  type PassRecipient,
  type PassRecipientsResponse,
} from '../desktop/types.js';

export type SurfaceMaskReason =
  | 'connecting'
  | 'disconnected'
  | 'unready'
  | 'resizing'
  | 'revoked'
  | 'deleted'
  | 'unverified';

export type BeforeCanvasPaintHook = (marker: ObservationMarker) => Promise<void> | void;

async function readApiErrorMessage(res: Response, fallback: string): Promise<string> {
  try {
    const body = (await res.json()) as DesktopApiErrorBody;
    return body.error?.message || fallback;
  } catch {
    return fallback;
  }
}

async function readApiErrorCode(res: Response): Promise<string> {
  try {
    const body = (await res.clone().json()) as DesktopApiErrorBody;
    return body.error?.code ?? '';
  } catch {
    return '';
  }
}

/** Shown when the chosen Pass recipient tab closed; never names ids or hub detail. */
const PASS_RECIPIENT_GONE_MESSAGE = 'That tab is no longer connected. Choose another recipient.';

/** Requester-facing wording per settled Ask for Control outcome (no ids). */
const REQUEST_OUTCOME_MESSAGES: Record<string, string> = {
  declined: 'The current operator declined your request for control. You can ask again.',
  canceled: 'You canceled your request for control. You can ask again.',
  expired:
    'Your request for control is no longer active because the operator or session changed. You can ask again if you still have access.',
};

/** A handoff answer that means "the world moved": refresh and re-choose, never retry blindly. */
function isStaleHandoffStatus(status: number): boolean {
  return status === 409 || status === 404 || status === 410;
}

/** Keeps the canvas focused: banner buttons act on mouse-up without taking focus on mouse-down. */
function preventFocusSteal(e: MouseEvent): void {
  e.preventDefault();
}

@customElement('scion-page-desktop-viewer')
export class ScionPageDesktopViewer extends LitElement {
  @property({ type: Object })
  pageData: PageData | null = null;

  @property({ type: String })
  projectId = '';

  @property({ type: String })
  desktopId = '';

  @query('canvas[data-testid="desktop-canvas"]')
  private canvasEl?: HTMLCanvasElement;

  @query('[data-testid="desktop-viewer-stage"]')
  private stageCardEl?: HTMLElement;

  @query('[data-testid="desktop-frame-count-value"]')
  private frameCountValueEl?: HTMLElement;

  @state() private enabled = false;
  @state() private projectName = '';
  @state() private desktop: DesktopSummary | null = null;
  @state() private loading = true;
  @state() private loadError: string | null = null;
  /**
   * Terminal loss of this desktop: access revoked, deleted as seen by a later
   * read, or unavailable after a Delete answered with a generic 404/410
   * (which never establishes removal and must not disclose existence).
   */
  @state() private terminalLoss: 'revoked' | 'deleted' | 'unavailable' | null = null;
  @state() private actionError: string | null = null;
  /** Unresolved Delete outcome that offers an explicit Retry Delete. */
  @state() private deleteRetryKind: DeleteOutcomeKind | null = null;
  @state() private actionBusy = false;
  @state() private isAdmin = false;
  @state() private manageAccessOpen = false;
  @state() private nativeFullscreen = false;
  @state() private expandedFullscreen = false;
  private adminCheckUserId = '';

  @state() private streamState: RfbConnectionState = 'disconnected';
  @state() private streamDetail: string | null = null;
  @state() private connectionId: string | null = null;
  @state() private canvasWidth = 1024;
  @state() private canvasHeight = 768;

  private paintedFrameCount = 0;
  private lastPaintedMarker: ObservationMarker | null = null;
  @state() private ackedMarker: ObservationMarker | null = null;
  @state() private isDrivingConnection = false;
  @state() private awaitingObservationAck = false;
  private hadHealthyFrame = false;
  private hadParticipantGrant = false;
  @state() private blockedInputCount = 0;

  /** Pass picker (driving tab only): server-labelled recipients, selection and inline message. */
  @state() private passPickerOpen = false;
  @state() private passRecipients: PassRecipient[] = [];
  @state() private passRecipientsLoading = false;
  @state() private passSelectedConnectionId: string | null = null;
  @state() private passNotice: string | null = null;
  private passRecipientsAllocationId = '';
  private passRecipientsControlGeneration = 0;

  /** Ask for Control queue as seen by the driver: requests set aside with Later and the inline message. */
  @state() private deferredRequestIds: ReadonlySet<string> = new Set();
  @state() private requestQueueOpen = false;
  @state() private requestNotice: string | null = null;
  /** Settled outcome of this tab's own last request (declined, canceled or expired), shown without taking focus. */
  @state() private requestOutcome: { reason: string; message: string } | null = null;
  private handledOutcomeRequestIds = new Set<string>();
  @state() private requestBusy = false;

  private rfbClient: DesktopRfbClient | null = null;
  private beforeCanvasPaintHook: BeforeCanvasPaintHook | null = null;
  private pollTimer: ReturnType<typeof setInterval> | null = null;
  private unmarkedRafId: number | null = null;
  private unmarkedFallbackTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingUnmarkedFrames: ParsedRfbFrame[] = [];
  private pendingUnmarkedEpoch = 0;
  private bufferedUnmarkedFrames: ParsedRfbFrame[] = [];
  private pendingCorrelatedPaintEpoch = 0;
  private cachedFullImageData: ImageData | null = null;
  private bootGeneration = 0;

  /**
   * Why the desktop surface is hidden behind an opaque mask, or null while the
   * live picture is revealed. Terminal reasons (`revoked`, `deleted`) are never
   * revealed again by this element.
   */
  @state() private surfaceMask: SurfaceMaskReason | null = null;
  /** Bumped on every mask/clear; a paint started under an older value is dropped. */
  private paintGeneration = 0;
  /** True until a full frame at the current geometry has been painted. */
  private needsFullFrame = true;
  private freshFullFramePainted = false;
  private unreadyRecoveryRequested = false;
  private sizedCanvas: HTMLCanvasElement | null = null;

  /** Tracks currently held physical keys (`event.code` -> sent RFB keysym). */
  private readonly pressedKeys = new Map<string, number>();
  /** Control generation on which `pressedKeys` were pressed. */
  private pressedKeysGeneration: number | null = null;
  /** Suppresses the keyup following a local Escape that exited full screen. */
  private suppressNextEscapeKeyUp = false;

  private readonly boundOnWindowBlur = (): void => {
    this.releaseAllPressedKeys(true);
  };

  private readonly boundOnVisibilityChange = (): void => {
    if (document.hidden) {
      this.releaseAllPressedKeys(true);
    }
  };

  private readonly boundOnFullscreenChange = (): void => {
    const fsEl = this.shadowRoot?.fullscreenElement ?? document.fullscreenElement;
    this.nativeFullscreen = Boolean(fsEl && (fsEl === this.stageCardEl || fsEl === this));
  };

  private readonly boundOnWindowKeyDown = (e: KeyboardEvent): void => {
    if (this.isFullscreen && e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      this.suppressNextEscapeKeyUp = true;
      this.handleLocalEscape();
    }
  };

  /**
   * Escape in full screen first closes an open handoff panel (the request
   * queue or the Pass picker) and only then leaves full screen. Neither step
   * touches control authority.
   */
  private handleLocalEscape(): void {
    if (this.requestQueueOpen || this.passPickerOpen) {
      this.requestQueueOpen = false;
      this.closePassPicker();
      return;
    }
    void this.exitFullscreen();
  }

  private get isFullscreen(): boolean {
    return this.nativeFullscreen || this.expandedFullscreen;
  }

  private readonly boundOnFlagsChanged = (): void => {
    const next = isFeatureEnabled(DESKTOPS_FLAG);
    if (next === this.enabled) return;
    this.enabled = next;
    if (next) {
      void this.bootWhenEnabled();
    } else {
      this.teardownStream();
    }
  };

  static override styles = css`
    :host {
      display: block;
    }

    .viewer-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 1rem;
    }

    .viewer-title {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .viewer-title h1 {
      margin: 0;
      font-size: 1.375rem;
      color: var(--scion-text);
    }

    .viewer-toolbar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    .toolbar-spacer {
      flex: 1 1 auto;
    }

    .status-banners {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      margin-bottom: 1rem;
    }

    .status-banner {
      display: flex;
      align-items: center;
      gap: 0.625rem;
      padding: 0.625rem 0.875rem;
      border-radius: var(--scion-radius);
      font-size: 0.875rem;
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
    }

    .status-banner.warning {
      background: var(--scion-warning-50);
      border-color: var(--scion-warning-200);
      color: var(--scion-warning-800);
    }

    .status-banner.danger {
      background: var(--scion-danger-50);
      border-color: var(--scion-danger-200);
      color: var(--scion-danger-800);
    }

    .status-banner.info {
      background: var(--scion-primary-50);
      border-color: var(--scion-primary-200);
      color: var(--scion-primary-800);
    }

    .stage-notices {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      padding: 0.5rem 0.875rem;
      border-bottom: 1px solid var(--scion-border);
      background: var(--scion-surface);
    }

    .stage-notices:empty {
      display: none;
    }

    .handoff-panel {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      padding: 0.625rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-primary-200);
      background: var(--scion-primary-50);
      color: var(--scion-primary-800);
      font-size: 0.875rem;
    }

    .handoff-panel-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-weight: 600;
    }

    .handoff-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .handoff-row-label {
      flex: 1 1 12rem;
      min-width: 0;
    }

    .handoff-actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
    }

    .handoff-btn {
      font: inherit;
      font-size: 0.8125rem;
      padding: 0.25rem 0.625rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      cursor: pointer;
    }

    .handoff-btn:hover:not(:disabled) {
      background: var(--scion-bg-subtle);
    }

    .handoff-btn:focus-visible {
      outline: 2px solid var(--scion-primary-500);
      outline-offset: 1px;
    }

    .handoff-btn:disabled {
      opacity: 0.6;
      cursor: default;
    }

    .handoff-btn.primary {
      background: var(--scion-primary-600);
      border-color: var(--scion-primary-600);
      color: var(--scion-neutral-50);
    }

    .handoff-btn[aria-selected='true'] {
      border-color: var(--scion-primary-500);
      box-shadow: inset 0 0 0 1px var(--scion-primary-500);
    }

    .handoff-note {
      font-size: 0.8125rem;
      color: var(--scion-danger-800);
    }

    .recipient-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .recipient-list button {
      width: 100%;
      text-align: left;
    }

    .viewer-layout {
      display: grid;
      grid-template-columns: minmax(0, 1fr) 18rem;
      gap: 1rem;
      align-items: start;
    }

    @media (max-width: 960px) {
      .viewer-layout {
        grid-template-columns: 1fr;
      }
    }

    .stage-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      overflow: hidden;
      display: flex;
      flex-direction: column;
    }

    .stage-card[data-fullscreen='expanded'] {
      position: fixed;
      inset: 0;
      z-index: 1000;
      border-radius: 0;
      border: none;
    }

    .stage-card:fullscreen {
      border-radius: 0;
      border: none;
      width: 100%;
      height: 100%;
    }

    .stage-topbar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      padding: 0.5rem 0.875rem;
      border-bottom: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .stage-topbar-group {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .canvas-shell {
      position: relative;
      display: flex;
      align-items: center;
      justify-content: center;
      min-height: 24rem;
      background: var(--scion-neutral-950);
    }

    .stage-card[data-fullscreen='expanded'] .canvas-shell,
    .stage-card:fullscreen .canvas-shell {
      flex: 1 1 auto;
      min-height: 0;
    }

    .canvas-shell[data-operating='true']::after {
      content: '';
      position: absolute;
      inset: 0;
      box-shadow: inset 0 0 0 4px var(--scion-success-500);
      pointer-events: none;
      z-index: 2;
    }

    canvas.desktop-canvas {
      display: block;
      max-width: 100%;
      max-height: 100%;
      width: auto;
      height: auto;
      outline: none;
      cursor: default;
    }

    canvas.desktop-canvas[data-input-state='enabled'] {
      cursor: crosshair;
    }

    canvas.desktop-canvas:focus-visible {
      box-shadow: 0 0 0 2px var(--scion-primary-500);
    }

    .canvas-overlay {
      position: absolute;
      inset: 0;
      z-index: 3;
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      gap: 0.75rem;
      padding: 1.5rem;
      text-align: center;
      background: var(--scion-neutral-900);
      color: var(--scion-neutral-100);
      /* Fully opaque: nothing of the desktop may show through. */
      opacity: 1;
      pointer-events: auto;
    }

    .canvas-overlay sl-icon {
      font-size: 2rem;
    }

    .return-link {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.375rem 0.75rem;
      font-size: 0.875rem;
      font-weight: 500;
      color: var(--scion-text);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      text-decoration: none;
    }

    .return-link:hover {
      border-color: var(--scion-primary-500);
      color: var(--scion-primary-600);
    }

    .panel-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin-bottom: 0.625rem;
    }

    .panel-header h2 {
      margin: 0;
    }

    .error-state-actions {
      margin-top: 0.75rem;
    }

    .side-panel {
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .panel-card {
      padding: 0.875rem 1rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    .panel-card h2 {
      margin: 0 0 0.625rem;
      font-size: 0.9375rem;
      color: var(--scion-text);
    }

    .operator-summary {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .muted-label {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .participant-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .participant-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      padding: 0.5rem 0.625rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.8125rem;
    }

    .participant-id {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      font-weight: 500;
      color: var(--scion-text);
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .participant-badges {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      flex-shrink: 0;
    }

    .connection-meta {
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      word-break: break-all;
    }
  `;

  /**
   * Installs an optional async hook invoked strictly AFTER a correlated RFB
   * refresh + `scion.observation_marker` arrives on the WebSocket and strictly
   * BEFORE the frame is painted to `<canvas>` and acknowledged via
   * `POST /control/ack-observation`. Used by the Phase 1.2 Playwright harness
   * to prove delayed-render input blocking (vdi-architect ruling a9fb96a9).
   */
  public setBeforeCanvasPaintHook(hook: BeforeCanvasPaintHook | null): void {
    this.beforeCanvasPaintHook = hook;
  }

  /** Returns the current negotiated WebSocket viewer connection ID, if any. */
  public getConnectionId(): string | null {
    return this.connectionId;
  }

  /**
   * Sends an RFB KeyEvent directly over the authenticated WebSocket stream.
   * Exposed for component tests verifying server-side Host Input Gate
   * enforcement independent of client-side UX gating.
   */
  public sendRawKeyEvent(down: boolean, keysym: number): boolean {
    return this.rfbClient?.sendKeyEvent(down, keysym) ?? false;
  }

  /**
   * Sends an RFB PointerEvent directly over the authenticated WebSocket stream.
   * Exposed for component tests verifying server-side Host Input Gate
   * enforcement independent of client-side UX gating.
   */
  public sendRawPointerEvent(buttonMask: number, x: number, y: number): boolean {
    return this.rfbClient?.sendPointerEvent(buttonMask, x, y) ?? false;
  }

  /** Triggers an explicit status refresh from `GET /api/v1/desktops/{id}`. */
  public async refreshStatus(): Promise<void> {
    await this.loadDesktop(false);
  }

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    window.addEventListener('blur', this.boundOnWindowBlur);
    window.addEventListener('keydown', this.boundOnWindowKeyDown, true);
    document.addEventListener('visibilitychange', this.boundOnVisibilityChange);
    document.addEventListener('fullscreenchange', this.boundOnFullscreenChange);
    this.resolveRouteIds();
    this.enabled = isFeatureEnabled(DESKTOPS_FLAG);
    if (this.enabled) {
      void this.bootWhenEnabled();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    window.removeEventListener('blur', this.boundOnWindowBlur);
    window.removeEventListener('keydown', this.boundOnWindowKeyDown, true);
    document.removeEventListener('visibilitychange', this.boundOnVisibilityChange);
    document.removeEventListener('fullscreenchange', this.boundOnFullscreenChange);
    this.teardownStream();
  }

  private resolveRouteIds(): void {
    if (this.projectId && this.desktopId) return;
    const path = this.pageData?.path || window.location.pathname;
    const parsed = parseProjectDesktopsRoute(path);
    if (!this.projectId && parsed.projectId) this.projectId = parsed.projectId;
    if (!this.desktopId && parsed.desktopId) this.desktopId = parsed.desktopId;
  }

  private async bootWhenEnabled(): Promise<void> {
    this.bootGeneration += 1;
    const gen = this.bootGeneration;
    this.resolveRouteIds();
    if (!this.desktopId) {
      this.loading = false;
      this.loadError = 'Desktop ID could not be resolved from the route.';
      return;
    }
    if (this.projectId) {
      const cached = projectLabelNow(this.projectId);
      this.projectName = cached?.label || this.projectId;
    }
    await this.loadDesktop(true, gen);
    if (!this.isConnected || !this.enabled || gen !== this.bootGeneration) {
      return;
    }
    if (this.desktop) {
      this.connectStream();
      this.startPolling();
    }
  }

  private startPolling(): void {
    this.stopPolling();
    this.pollTimer = setInterval(() => {
      if (this.enabled && this.desktopId) {
        void this.loadDesktop(false);
      }
    }, 3000);
  }

  private stopPolling(): void {
    if (this.pollTimer !== null) {
      clearInterval(this.pollTimer);
      this.pollTimer = null;
    }
  }

  private cancelScheduledUnmarkedPaint(): void {
    if (this.unmarkedRafId !== null) {
      if (typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(this.unmarkedRafId);
      }
      this.unmarkedRafId = null;
    }
    if (this.unmarkedFallbackTimer !== null) {
      clearTimeout(this.unmarkedFallbackTimer);
      this.unmarkedFallbackTimer = null;
    }
  }

  private setCanvasSize(width: number, height: number): void {
    const canvas = this.canvasEl;
    if (canvas) {
      canvas.width = width;
      canvas.height = height;
    }
    this.canvasWidth = width;
    this.canvasHeight = height;
  }

  /** Zeroes every pixel of the `<canvas>` and the cached RGBA backing buffer. */
  private clearSurfacePixels(): void {
    if (this.cachedFullImageData) {
      this.cachedFullImageData.data.fill(0);
    }
    this.cachedFullImageData = null;
    const canvas = this.canvasEl;
    const ctx = canvas?.getContext('2d');
    if (canvas && ctx) {
      ctx.clearRect(0, 0, canvas.width, canvas.height);
    }
  }

  /**
   * Immediately hides the desktop behind an opaque mask, clears the canvas and
   * all backing/queued frame buffers, and invalidates every queued or delayed
   * paint so no pixel of the previous picture can reappear. Reveal requires a
   * fresh full frame at the current geometry (see `tryRevealSurface`).
   */
  private maskSurface(reason: SurfaceMaskReason): void {
    this.paintGeneration += 1;
    this.cancelScheduledUnmarkedPaint();
    this.pendingUnmarkedFrames = [];
    this.pendingUnmarkedEpoch = 0;
    this.bufferedUnmarkedFrames = [];
    this.pendingCorrelatedPaintEpoch = 0;
    this.clearSurfacePixels();
    this.rfbClient?.invalidatePendingRender();
    this.needsFullFrame = true;
    this.freshFullFramePainted = false;
    this.unreadyRecoveryRequested = false;
    this.ackedMarker = null;
    this.awaitingObservationAck = false;
    this.surfaceMask = reason;
  }

  private tryRevealSurface(): void {
    const reason = this.surfaceMask;
    if (reason === null || reason === 'revoked' || reason === 'deleted' || reason === 'unverified')
      return;
    if (!this.freshFullFramePainted || this.streamState !== 'connected') return;
    if (!this.desktop || this.isCaptureUnready()) return;
    this.surfaceMask = null;
  }

  private isPaintCurrent(generation: number, client: DesktopRfbClient | null): boolean {
    return generation === this.paintGeneration && client !== null && client === this.rfbClient;
  }

  private teardownStream(reason: SurfaceMaskReason = 'disconnected'): void {
    this.bootGeneration += 1;
    this.stopPolling();
    this.maskSurface(reason);
    this.releaseAllPressedKeys(false);
    this.isDrivingConnection = false;
    this.rfbClient?.disconnect();
    this.rfbClient = null;
  }

  private async loadDesktop(initial: boolean, expectedGen?: number): Promise<void> {
    if (!this.isConnected || !this.desktopId || !isFeatureEnabled(DESKTOPS_FLAG)) return;
    const gen = expectedGen ?? this.bootGeneration;
    if (initial) {
      this.loading = true;
      this.loadError = null;
    }
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(this.desktopId)}`, {
        authErrors: 'caller',
      });
      if (!this.isConnected || !this.enabled || gen !== this.bootGeneration) {
        return;
      }
      if (!res.ok) {
        const msg = await readApiErrorMessage(res, `Failed to load desktop (${res.status})`);
        const gone = res.status === 404 || res.status === 410;
        const revoked = res.status === 401 || res.status === 403;
        if (gone || revoked) {
          // Mask and clear before the page state changes so the last picture
          // cannot linger for even one render.
          const lossReason = gone ? 'deleted' : 'revoked';
          this.terminalLoss = lossReason;
          this.manageAccessOpen = false;
          void this.exitFullscreen();
          this.teardownStream(lossReason);
          this.loadError = msg;
          this.desktop = null;
          if (initial) {
            this.loading = false;
          }
        } else if (initial) {
          this.loadError = msg;
        }
        return;
      }
      const data = (await res.json()) as DesktopSummary;
      if (!this.isConnected || !this.enabled || gen !== this.bootGeneration) {
        return;
      }
      const uid = this.getCurrentUserId();
      const hasGrant = Boolean(uid && data.participants?.some((p) => p.principal_id === uid));
      if (hasGrant) {
        this.hadParticipantGrant = true;
      } else if (
        uid &&
        (this.hadParticipantGrant ||
          (!this.isAdmin && !initial && this.streamState !== 'connected'))
      ) {
        // Participant grant was removed while the user still holds project read
        // access (GET /desktops/{id} returns 200 without them in participants).
        this.terminalLoss = 'revoked';
        this.manageAccessOpen = false;
        void this.exitFullscreen();
        this.teardownStream('revoked');
        this.loadError = 'Your access to this desktop was removed.';
        this.desktop = null;
        if (initial) {
          this.loading = false;
        }
        return;
      }
      if (data.source_unverified) {
        // A saved record on an unverified fixed-console source: mask, clear
        // and close the stream for good. Nothing is reopened or repainted.
        this.desktop = data;
        this.teardownStream('unverified');
        return;
      }
      const prevCanSend = this.canSendInput();
      this.desktop = data;
      this.reconcileHandoffState(data);
      if (
        this.pressedKeysGeneration !== null &&
        data.control_generation !== this.pressedKeysGeneration
      ) {
        // Generation advanced: clear locally tracked keys without sending stale cross-gen releases.
        this.releaseAllPressedKeys(false);
      } else if (prevCanSend && !this.canSendInput()) {
        // Lost readiness on the same generation: release held keys if still active on that generation.
        this.releaseAllPressedKeys(true);
      }
      this.syncSurfaceWithCaptureReadiness();
      if (data.frame_ready && !data.gray_screen_detected) {
        this.hadHealthyFrame = true;
      }
      dispatchPageTitle(this, data.name || 'Desktop', this.projectName || this.projectId);
    } catch (err) {
      if (!this.isConnected || !this.enabled || gen !== this.bootGeneration) {
        return;
      }
      if (initial) {
        this.loadError = err instanceof Error ? err.message : 'Failed to load desktop';
      }
    } finally {
      if (initial && this.isConnected && gen === this.bootGeneration) {
        this.loading = false;
      }
    }
  }

  /**
   * Masks and clears the surface when capture becomes unready; on recovery
   * drops anything painted meanwhile and asks for a fresh full frame, and
   * reveals only once that frame has been painted.
   */
  private syncSurfaceWithCaptureReadiness(): void {
    if (
      this.surfaceMask === 'revoked' ||
      this.surfaceMask === 'deleted' ||
      this.surfaceMask === 'unverified'
    ) {
      return;
    }
    if (this.isCaptureUnready()) {
      if (this.surfaceMask !== 'unready') {
        this.maskSurface('unready');
      }
      return;
    }
    if (this.surfaceMask === 'unready' && !this.unreadyRecoveryRequested) {
      this.unreadyRecoveryRequested = true;
      this.paintGeneration += 1;
      this.clearSurfacePixels();
      this.needsFullFrame = true;
      this.freshFullFramePainted = false;
      this.rfbClient?.requestFullRefresh();
      return;
    }
    this.tryRevealSurface();
  }

  /**
   * Opens (or reopens) the authenticated same-origin WebSocket RFB stream as
   * an observer. Never auto-claims control on connect or reconnect.
   */
  public connectStream(): void {
    if (!this.isConnected || !this.desktopId || !isFeatureEnabled(DESKTOPS_FLAG)) return;
    this.actionError = null;
    this.ackedMarker = null;
    this.isDrivingConnection = false;
    this.lastPaintedMarker = null;
    this.awaitingObservationAck = false;
    this.connectionId = null;
    this.releaseAllPressedKeys(false);

    this.maskSurface('connecting');

    const origin =
      window.location.origin && window.location.origin !== 'null'
        ? window.location.origin
        : 'http://localhost';
    const basePrefix = new URL(fullPageUrl('/'), origin).pathname.replace(/\/+$/, '');
    const streamUrl = buildDesktopStreamWebSocketUrl(this.desktopId, origin, basePrefix);

    this.rfbClient?.disconnect();
    this.rfbClient = new DesktopRfbClient({
      onStateChange: (nextState, detail): void => {
        this.streamState = nextState;
        this.streamDetail = detail ?? null;
        if (nextState === 'disconnected' || nextState === 'error') {
          this.releaseAllPressedKeys(false);
          if (
            this.surfaceMask !== 'revoked' &&
            this.surfaceMask !== 'deleted' &&
            this.surfaceMask !== 'unverified'
          ) {
            this.maskSurface('disconnected');
          }
          void this.loadDesktop(false);
        }
      },
      onServerInit: (init): void => {
        this.setCanvasSize(init.width || 1024, init.height || 768);
      },
      onGeometryChange: (width, height): void => {
        // Grow or shrink: drop every old pixel and queued paint now, resize the
        // surface, and hold reveal until a full frame at the new size paints.
        this.maskSurface('resizing');
        this.setCanvasSize(width, height);
        this.rfbClient?.requestFullRefresh();
      },
      onConnectionId: (connId): void => {
        this.connectionId = connId;
      },
      onFrameDecoded: (frame, frameEpoch): void => {
        // Coalesce unmarked frames into a single requestAnimationFrame paint
        // pass rather than decoding/painting synchronously on every incoming
        // WebSocket frame. While a correlated refresh is awaiting paint,
        // coalesce unmarked updates into the post-paint buffer.
        if (this.pendingCorrelatedPaintEpoch !== 0) {
          this.coalesceFrameInto(this.bufferedUnmarkedFrames, frame);
          return;
        }
        this.coalesceFrameInto(this.pendingUnmarkedFrames, frame);
        this.pendingUnmarkedEpoch = frameEpoch;
        this.scheduleUnmarkedRafPaint();
      },
      onCorrelatedRefresh: (frame, marker, epoch): void => {
        this.cancelScheduledUnmarkedPaint();
        this.pendingUnmarkedFrames = [];
        this.pendingUnmarkedEpoch = 0;
        this.bufferedUnmarkedFrames = [];
        this.pendingCorrelatedPaintEpoch = epoch;
        void this.paintAndAcknowledge(frame, marker, epoch);
      },
    });
    this.rfbClient.connect(streamUrl);
  }

  private isFullFrame(frame: ParsedRfbFrame): boolean {
    return (
      frame.rects.length === 1 &&
      frame.rects[0].x === 0 &&
      frame.rects[0].y === 0 &&
      frame.rects[0].width === frame.width &&
      frame.rects[0].height === frame.height
    );
  }

  private coalesceFrameInto(queue: ParsedRfbFrame[], frame: ParsedRfbFrame): void {
    if (this.isFullFrame(frame)) {
      queue.length = 0;
      queue.push(frame);
      return;
    }
    if (queue.length >= 64) {
      queue.shift();
    }
    queue.push(frame);
  }

  private scheduleUnmarkedRafPaint(): void {
    if (this.unmarkedRafId !== null || this.unmarkedFallbackTimer !== null) {
      return;
    }
    const generation = this.paintGeneration;
    const client = this.rfbClient;
    const flush = (): void => {
      this.unmarkedRafId = null;
      this.unmarkedFallbackTimer = null;
      if (!this.isPaintCurrent(generation, client)) {
        return;
      }
      const frames = this.pendingUnmarkedFrames;
      const epoch = this.pendingUnmarkedEpoch;
      this.pendingUnmarkedFrames = [];
      this.pendingUnmarkedEpoch = 0;
      if (frames.length === 0 || !this.rfbClient?.isFrameEpochCurrent(epoch)) {
        return;
      }
      if (this.pendingCorrelatedPaintEpoch !== 0) {
        for (const f of frames) {
          this.coalesceFrameInto(this.bufferedUnmarkedFrames, f);
        }
        return;
      }
      if (this.beforeCanvasPaintHook) {
        return;
      }
      for (const f of frames) {
        this.paintFrameToCanvas(f);
      }
    };
    if (typeof requestAnimationFrame === 'function') {
      this.unmarkedRafId = requestAnimationFrame(flush);
    } else {
      this.unmarkedFallbackTimer = setTimeout(flush, 0);
    }
  }

  override willUpdate(changed: PropertyValues): void {
    if (changed.has('pageData')) void this.refreshAdminStatus();
  }

  private async refreshAdminStatus(): Promise<void> {
    const uid = this.getCurrentUserId();
    if (uid === this.adminCheckUserId) return;
    this.adminCheckUserId = uid;
    this.isAdmin = false;
    const admin = await isHubAdmin(uid);
    if (this.adminCheckUserId === uid) this.isAdmin = admin;
  }

  override updated(): void {
    const canvas = this.canvasEl;
    if (canvas && canvas !== this.sizedCanvas) {
      // Size a (re)created canvas once. Dimensions are never bound in the
      // template: re-assigning a canvas dimension resets its bitmap, which
      // would wipe a frame painted before the re-render.
      this.sizedCanvas = canvas;
      canvas.width = this.canvasWidth;
      canvas.height = this.canvasHeight;
    }
    this.syncFrameCounterDom();
  }

  private syncFrameCounterDom(): void {
    const el = this.frameCountValueEl;
    if (!el) return;
    el.textContent = String(this.paintedFrameCount);
  }

  /**
   * Paints `frame` and returns true, or returns false without touching the
   * canvas when the frame cannot be shown yet: until a full frame at the
   * current geometry has been painted, partial updates (and updates at an
   * unannounced different size) are dropped and a full refresh is requested, so
   * pixels of an earlier geometry can never survive next to new ones.
   */
  private paintFrameToCanvas(frame: ParsedRfbFrame): boolean {
    const canvas = this.canvasEl;
    if (!canvas) return false;
    const full = this.isFullFrame(frame);
    const sizeDiffers = canvas.width !== frame.width || canvas.height !== frame.height;
    if (!full && (this.needsFullFrame || sizeDiffers)) {
      if (sizeDiffers && this.surfaceMask === null) {
        this.maskSurface('resizing');
      }
      this.rfbClient?.requestFullRefresh();
      return false;
    }
    if (sizeDiffers) {
      // A full frame at a new size replaces the whole surface; resizing the
      // canvas also clears it.
      this.setCanvasSize(frame.width, frame.height);
      this.cachedFullImageData = null;
    }
    const ctx = canvas.getContext('2d');
    for (const rect of frame.rects) {
      if (!ctx) break;
      if (rect.width === 0 || rect.height === 0) continue;
      if (rect.width === canvas.width && rect.height === canvas.height) {
        if (
          !this.cachedFullImageData ||
          this.cachedFullImageData.width !== rect.width ||
          this.cachedFullImageData.height !== rect.height
        ) {
          this.cachedFullImageData = ctx.createImageData(rect.width, rect.height);
        }
        copyRfbRectToRgba(rect.rawPixels, this.cachedFullImageData.data);
        ctx.putImageData(this.cachedFullImageData, rect.x, rect.y);
      } else {
        const imageData = ctx.createImageData(rect.width, rect.height);
        copyRfbRectToRgba(rect.rawPixels, imageData.data);
        ctx.putImageData(imageData, rect.x, rect.y);
      }
    }
    if (full) {
      this.needsFullFrame = false;
      this.freshFullFramePainted = true;
    }
    this.paintedFrameCount += 1;
    this.syncFrameCounterDom();
    this.tryRevealSurface();
    return true;
  }

  /**
   * Decodes & paints `frame` onto `<canvas>` FIRST, and ONLY AFTER canvas
   * paint completes (and `epoch` is still current) sends the authenticated
   * correlated acknowledgment to `POST /api/v1/desktops/{id}/control/ack-observation`.
   */
  private async paintAndAcknowledge(
    frame: ParsedRfbFrame,
    marker: ObservationMarker,
    epoch: number
  ): Promise<void> {
    const generation = this.paintGeneration;
    const client = this.rfbClient;
    const isCurrent = (): boolean =>
      this.isPaintCurrent(generation, client) && !!client?.isRenderEpochCurrent(epoch);
    this.awaitingObservationAck = true;
    try {
      if (this.beforeCanvasPaintHook) {
        await this.beforeCanvasPaintHook(marker);
      }
      if (!isCurrent()) {
        return;
      }

      // Ensure `<canvas>` is rendered before painting.
      await this.updateComplete;
      if (!isCurrent()) {
        return;
      }

      if (!this.paintFrameToCanvas(frame)) {
        // Not a full frame at the current geometry: nothing was painted, so
        // nothing is acknowledged; a full refresh was requested.
        return;
      }
      this.lastPaintedMarker = marker;
      this.canvasEl?.setAttribute('data-last-painted-seq', String(marker.observation_seq));
      const buffered = this.bufferedUnmarkedFrames;
      this.bufferedUnmarkedFrames = [];
      if (this.pendingCorrelatedPaintEpoch === epoch) {
        this.pendingCorrelatedPaintEpoch = 0;
      }
      for (const extra of buffered) {
        if (extra.width === frame.width && extra.height === frame.height) {
          this.paintFrameToCanvas(extra);
        }
      }
      this.hadHealthyFrame = true;

      if (!isCurrent()) {
        return;
      }

      const payload: AckObservationPayload = {
        connection_id: marker.connection_id,
        correlation_token: marker.correlation_token,
        observation_seq: marker.observation_seq,
        session_generation: marker.session_generation,
        control_generation: marker.control_generation,
        width: marker.width,
        height: marker.height,
      };
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(this.desktopId)}/control/ack-observation`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
          authErrors: 'caller',
        }
      );
      if (!isCurrent()) {
        return;
      }
      if (res.ok) {
        let driving = false;
        try {
          const ackBody = (await res.json()) as { is_driving_connection?: boolean };
          driving = ackBody.is_driving_connection === true;
        } catch {
          driving = false;
        }
        if (!isCurrent()) {
          return;
        }
        this.ackedMarker = marker;
        this.isDrivingConnection = driving;
        this.awaitingObservationAck = false;
        await this.loadDesktop(false);
      } else {
        this.isDrivingConnection = false;
        this.awaitingObservationAck = false;
      }
    } catch {
      if (isCurrent()) {
        this.awaitingObservationAck = false;
      }
    } finally {
      if (this.pendingCorrelatedPaintEpoch === epoch) {
        this.pendingCorrelatedPaintEpoch = 0;
        this.bufferedUnmarkedFrames = [];
      }
    }
  }

  private isCaptureUnready(): boolean {
    if (!this.desktop) return true;
    return !this.desktop.frame_ready || this.desktop.gray_screen_detected;
  }

  private isObservationAckedForCurrentGeneration(): boolean {
    if (!this.desktop || !this.ackedMarker || !this.connectionId) return false;
    return (
      this.ackedMarker.connection_id === this.connectionId &&
      this.ackedMarker.control_generation === this.desktop.control_generation &&
      this.ackedMarker.session_generation === this.desktop.session_generation
    );
  }

  private getCurrentUserId(): string {
    return this.pageData?.user?.id ?? '';
  }

  private getCurrentUserParticipant(): DesktopParticipant | undefined {
    const uid = this.getCurrentUserId();
    if (!uid || !this.desktop?.participants) return undefined;
    return this.desktop.participants.find((p) => p.principal_id === uid);
  }

  private isCurrentUserActiveOperator(): boolean {
    const uid = this.getCurrentUserId();
    if (
      !uid ||
      !this.desktop ||
      this.desktop.control_state !== 'active' ||
      !this.desktop.active_operator_id
    ) {
      return false;
    }
    return this.desktop.active_operator_id === uid;
  }

  private canSendInput(): boolean {
    if (this.streamState !== 'connected') return false;
    if (!this.desktop || this.desktop.control_state !== 'active' || this.desktop.control_paused) {
      return false;
    }
    if (this.desktop.watch_only === true) return false;
    if (this.isCaptureUnready()) return false;
    if (!this.isCurrentUserActiveOperator()) return false;
    if (!this.isDrivingConnection) return false;
    if (this.awaitingObservationAck) return false;
    if (!this.isObservationAckedForCurrentGeneration()) return false;
    return true;
  }

  /** Pending Ask for Control request made from this very tab, if any. */
  private pendingOwnRequest(): DesktopControlRequest | undefined {
    if (!this.connectionId) return undefined;
    return this.desktop?.control_requests?.find(
      (r) => r.requester_connection_id === this.connectionId
    );
  }

  /** True while this tab is the one actually driving (acked, unpaused). */
  private isDrivingHere(): boolean {
    return (
      this.isCurrentUserActiveOperator() &&
      !this.desktop?.control_paused &&
      this.isDrivingConnection &&
      this.streamState === 'connected'
    );
  }

  /**
   * True when the same authenticated human is driving from another live tab:
   * this tab observes and may offer Move Control Here. Never true for the
   * driving tab itself and never acted on automatically.
   */
  private isSameHumanDrivingElsewhere(): boolean {
    const d = this.desktop;
    if (!d || !this.connectionId || this.streamState !== 'connected') return false;
    if (d.control_state !== 'active' || d.control_paused || d.watch_only === true) return false;
    if (!this.isCurrentUserActiveOperator() || d.active_operator_kind === 'agent') return false;
    if (this.isDrivingConnection) return false;
    const driving = d.active_driving_connection_id;
    return Boolean(driving && driving !== this.connectionId);
  }

  /** True when this observing Owner/Operator tab may ask another human driver for control. */
  private canAskForControl(canOperateRole: boolean): boolean {
    const d = this.desktop;
    if (!d || !canOperateRole || !this.connectionId || this.streamState !== 'connected') {
      return false;
    }
    if (d.control_state !== 'active' || d.control_paused || d.watch_only === true) return false;
    if (!d.active_operator_id || d.active_operator_kind === 'agent') return false;
    return d.active_operator_id !== this.getCurrentUserId();
  }

  /**
   * Surfaces why this tab's own request settled. The notice is an in-page
   * status banner: nothing here moves focus. Outcomes are shown once per
   * request and dropped when this tab is driving or asks again.
   */
  private reconcileRequestOutcome(data: DesktopSummary): void {
    if (!this.connectionId) return;
    if (
      (data.control_requests ?? []).some((r) => r.requester_connection_id === this.connectionId)
    ) {
      this.requestOutcome = null;
      return;
    }
    for (const o of data.control_request_outcomes ?? []) {
      if (o.requester_connection_id !== this.connectionId) continue;
      if (this.handledOutcomeRequestIds.has(o.request_id)) continue;
      this.handledOutcomeRequestIds.add(o.request_id);
      const message = REQUEST_OUTCOME_MESSAGES[o.reason] ?? REQUEST_OUTCOME_MESSAGES.expired;
      this.requestOutcome = this.isDrivingHere() ? null : { reason: o.reason, message };
    }
  }

  private reconcileHandoffState(data: DesktopSummary): void {
    this.reconcileRequestOutcome(data);
    const live = new Set((data.control_requests ?? []).map((r) => r.request_id));
    if (Array.from(this.deferredRequestIds).some((id) => !live.has(id))) {
      this.deferredRequestIds = new Set(
        Array.from(this.deferredRequestIds).filter((id) => live.has(id))
      );
    }
    if (live.size === 0) {
      this.requestQueueOpen = false;
    }
    if (this.passPickerOpen && !this.isCurrentUserActiveOperator()) {
      this.closePassPicker();
    }
  }

  private closePassPicker(): void {
    this.passPickerOpen = false;
    this.passRecipients = [];
    this.passSelectedConnectionId = null;
    this.passNotice = null;
    this.passRecipientsLoading = false;
  }

  private async openPassPicker(): Promise<void> {
    if (!this.desktop || !this.connectionId) return;
    this.passPickerOpen = true;
    this.passNotice = null;
    await this.loadPassRecipients();
  }

  private async loadPassRecipients(keepNotice?: string): Promise<void> {
    if (!this.desktop || !this.connectionId) return;
    this.passRecipientsLoading = true;
    this.passSelectedConnectionId = null;
    try {
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(this.desktop.id)}/control/recipients?connection_id=${encodeURIComponent(this.connectionId)}`,
        { authErrors: 'caller', cache: 'no-store' }
      );
      if (!res.ok) {
        this.passRecipients = [];
        this.passNotice = await readApiErrorMessage(
          res,
          `Could not load who can receive control (${res.status})`
        );
        return;
      }
      const body = (await res.json()) as PassRecipientsResponse;
      this.passRecipients = body.recipients ?? [];
      this.passRecipientsAllocationId = body.allocation_id ?? '';
      this.passRecipientsControlGeneration = body.control_generation ?? 0;
      if (this.passRecipients.length === 0) {
        this.passNotice = keepNotice
          ? `${keepNotice} Nobody else is currently able to receive control.`
          : 'Nobody is currently able to receive control.';
      }
    } catch (err) {
      this.passRecipients = [];
      this.passNotice = err instanceof Error ? err.message : 'Could not load recipients';
    } finally {
      this.passRecipientsLoading = false;
    }
  }

  /**
   * Submits a Pass bound to exactly one live tab chosen from the server list.
   * A stale answer (409/404/410) refreshes the list and asks the user to pick
   * again; the client never substitutes a sibling tab.
   */
  private async handlePassSubmit(): Promise<void> {
    const d = this.desktop;
    const target = this.passRecipients.find(
      (r) => r.connection_id === this.passSelectedConnectionId
    );
    if (!d || !this.connectionId || !target || this.actionBusy) return;
    this.actionBusy = true;
    this.passNotice = null;
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(d.id)}/control/pass`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          to_principal_id: target.principal_id,
          to_connection_id: target.connection_id,
          from_connection_id: this.connectionId,
          expected_allocation_id: this.passRecipientsAllocationId || d.allocation_id,
          expected_session_generation: d.session_generation,
          expected_control_generation: this.passRecipientsControlGeneration || d.control_generation,
        }),
        authErrors: 'caller',
      });
      if (!res.ok) {
        const code = await readApiErrorCode(res);
        const msg = await readApiErrorMessage(res, `Failed to pass control (${res.status})`);
        if (code === 'target_connection_unavailable') {
          this.passNotice = PASS_RECIPIENT_GONE_MESSAGE;
          await this.loadPassRecipients(PASS_RECIPIENT_GONE_MESSAGE);
        } else if (isStaleHandoffStatus(res.status)) {
          this.passNotice = `${msg} The list was refreshed — choose a recipient again.`;
          await this.loadPassRecipients();
        } else {
          this.passNotice = msg;
        }
        return;
      }
      this.releaseAllPressedKeys(false);
      this.ackedMarker = null;
      this.isDrivingConnection = false;
      this.desktop = (await res.json()) as DesktopSummary;
      this.closePassPicker();
    } catch (err) {
      this.passNotice = err instanceof Error ? err.message : 'Failed to pass control';
    } finally {
      this.actionBusy = false;
    }
  }

  /**
   * Move Control Here: an explicit, user-initiated move of control from this
   * human's driving tab to this tab. Bound to the allocation, both generations
   * and both exact connections; this tab stays Observing until its own fresh
   * rendered acknowledgment.
   */
  private async handleMoveControlHere(): Promise<void> {
    const d = this.desktop;
    if (!d || !this.connectionId || this.actionBusy || !this.isSameHumanDrivingElsewhere()) return;
    this.actionBusy = true;
    this.actionError = null;
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(d.id)}/control/move`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          from_connection_id: d.active_driving_connection_id,
          to_connection_id: this.connectionId,
          expected_allocation_id: d.allocation_id,
          expected_session_generation: d.session_generation,
          expected_control_generation: d.control_generation,
        }),
        authErrors: 'caller',
      });
      if (!res.ok) {
        const msg = await readApiErrorMessage(res, `Failed to move control (${res.status})`);
        this.actionError = isStaleHandoffStatus(res.status)
          ? `${msg} Control did not move; the status was refreshed.`
          : msg;
        await this.loadDesktop(false);
        return;
      }
      this.ackedMarker = null;
      this.isDrivingConnection = false;
      this.desktop = (await res.json()) as DesktopSummary;
    } catch (err) {
      this.actionError = err instanceof Error ? err.message : 'Failed to move control';
    } finally {
      this.actionBusy = false;
    }
  }

  private async handleAskForControl(): Promise<void> {
    const d = this.desktop;
    if (!d || !this.connectionId || this.requestBusy) return;
    this.requestBusy = true;
    this.requestNotice = null;
    this.requestOutcome = null;
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(d.id)}/control/requests`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          connection_id: this.connectionId,
          allocation_id: d.allocation_id,
          expected_session_generation: d.session_generation,
          expected_control_generation: d.control_generation,
        }),
        authErrors: 'caller',
      });
      if (!res.ok) {
        this.requestNotice = await readApiErrorMessage(
          res,
          `Could not ask for control (${res.status})`
        );
      }
      await this.loadDesktop(false);
    } catch (err) {
      this.requestNotice = err instanceof Error ? err.message : 'Could not ask for control';
    } finally {
      this.requestBusy = false;
    }
  }

  private async handleCancelRequest(): Promise<void> {
    const d = this.desktop;
    const own = this.pendingOwnRequest();
    if (!d || !own || this.requestBusy) return;
    this.requestBusy = true;
    this.requestNotice = null;
    try {
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(d.id)}/control/requests/${encodeURIComponent(own.request_id)}`,
        { method: 'DELETE', authErrors: 'caller' }
      );
      if (!res.ok && res.status !== 404) {
        this.requestNotice = await readApiErrorMessage(
          res,
          `Could not cancel the request (${res.status})`
        );
      }
      await this.loadDesktop(false);
    } catch (err) {
      this.requestNotice = err instanceof Error ? err.message : 'Could not cancel the request';
    } finally {
      this.requestBusy = false;
    }
  }

  private async handleDeclineRequest(req: DesktopControlRequest): Promise<void> {
    const d = this.desktop;
    if (!d || this.requestBusy) return;
    this.requestBusy = true;
    this.requestNotice = null;
    try {
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(d.id)}/control/requests/${encodeURIComponent(req.request_id)}/decline`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ connection_id: this.connectionId }),
          authErrors: 'caller',
        }
      );
      if (!res.ok && res.status !== 404) {
        this.requestNotice = await readApiErrorMessage(
          res,
          `Could not decline the request (${res.status})`
        );
      }
      await this.loadDesktop(false);
    } catch (err) {
      this.requestNotice = err instanceof Error ? err.message : 'Could not decline the request';
    } finally {
      this.requestBusy = false;
    }
  }

  /**
   * Pass to the exact tab that asked. The request id binds the Pass; the Hub
   * refuses it when the request was withdrawn, the tab left, the role changed
   * or the driver or generation moved, and the stale row is dropped on refresh.
   */
  private async handlePassToRequest(req: DesktopControlRequest): Promise<void> {
    const d = this.desktop;
    if (!d || !this.connectionId || this.requestBusy) return;
    this.requestBusy = true;
    this.requestNotice = null;
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(d.id)}/control/pass`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          request_id: req.request_id,
          to_principal_id: req.requester_principal_id,
          to_connection_id: req.requester_connection_id,
          from_connection_id: this.connectionId,
          expected_allocation_id: d.allocation_id,
          expected_session_generation: d.session_generation,
          expected_control_generation: d.control_generation,
        }),
        authErrors: 'caller',
      });
      if (!res.ok) {
        const msg = await readApiErrorMessage(res, `Failed to pass control (${res.status})`);
        this.requestNotice = isStaleHandoffStatus(res.status)
          ? `${msg} That request is no longer valid; the queue was refreshed.`
          : msg;
        await this.loadDesktop(false);
        return;
      }
      this.releaseAllPressedKeys(false);
      this.ackedMarker = null;
      this.isDrivingConnection = false;
      this.desktop = (await res.json()) as DesktopSummary;
      this.reconcileHandoffState(this.desktop);
    } catch (err) {
      this.requestNotice = err instanceof Error ? err.message : 'Failed to pass control';
    } finally {
      this.requestBusy = false;
    }
  }

  private deferRequest(req: DesktopControlRequest): void {
    this.deferredRequestIds = new Set([...this.deferredRequestIds, req.request_id]);
    this.requestQueueOpen = false;
  }

  private async handleTakeControl(): Promise<void> {
    if (!this.desktop || this.actionBusy) return;
    if (!this.connectionId) {
      this.actionError = 'Stream connection is not yet ready; wait for initial connection.';
      return;
    }
    this.actionBusy = true;
    this.actionError = null;
    this.ackedMarker = null;
    try {
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(this.desktop.id)}/control/take`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            expected_generation: this.desktop.control_generation,
            connection_id: this.connectionId,
          }),
          authErrors: 'caller',
        }
      );
      if (!res.ok) {
        this.actionError = await readApiErrorMessage(res, `Failed to take control (${res.status})`);
        return;
      }
      this.desktop = (await res.json()) as DesktopSummary;
    } catch (err) {
      this.actionError = err instanceof Error ? err.message : 'Failed to take control';
    } finally {
      this.actionBusy = false;
    }
  }

  private async handlePauseControl(): Promise<void> {
    if (!this.desktop || this.actionBusy) return;
    this.releaseAllPressedKeys(true);
    this.actionBusy = true;
    this.actionError = null;
    this.ackedMarker = null;
    try {
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(this.desktop.id)}/control/pause`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            expected_generation: this.desktop.control_generation,
          }),
          authErrors: 'caller',
        }
      );
      if (!res.ok) {
        this.actionError = await readApiErrorMessage(
          res,
          `Failed to pause control (${res.status})`
        );
        return;
      }
      this.desktop = (await res.json()) as DesktopSummary;
      this.releaseAllPressedKeys(false);
    } catch (err) {
      this.actionError = err instanceof Error ? err.message : 'Failed to pause control';
    } finally {
      this.actionBusy = false;
    }
  }

  private async handleDisconnect(): Promise<void> {
    if (!this.desktop || this.actionBusy) return;
    const wasDriving = this.isCurrentUserActiveOperator() && this.isDrivingConnection;
    this.releaseAllPressedKeys(wasDriving);
    this.actionError = null;
    if (wasDriving) {
      try {
        await apiFetch(`/api/v1/desktops/${encodeURIComponent(this.desktop.id)}/control/pause`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            expected_generation: this.desktop.control_generation,
          }),
          authErrors: 'caller',
        });
      } catch {
        // Best-effort pause before closing the stream; host also pauses on driver disconnect.
      }
    }
    this.isDrivingConnection = false;
    this.connectionId = null;
    this.streamState = 'disconnected';
    this.streamDetail = 'Disconnected';
    this.maskSurface('disconnected');
    this.rfbClient?.disconnect();
    this.rfbClient = null;
    void this.loadDesktop(false);
  }

  private handleReconnect(): void {
    if (this.terminalLoss !== null) return;
    // Reconnect reopens the stream strictly as an observer without auto-claiming control.
    this.connectStream();
  }

  public async enterFullscreen(): Promise<void> {
    this.manageAccessOpen = false;
    const stage = this.stageCardEl;
    if (
      stage &&
      typeof stage.requestFullscreen === 'function' &&
      document.fullscreenEnabled !== false
    ) {
      try {
        await stage.requestFullscreen();
        this.nativeFullscreen = true;
        this.expandedFullscreen = false;
        return;
      } catch {
        // Fall through to expanded in-page view when Fullscreen API is unavailable or blocked.
      }
    }
    this.expandedFullscreen = true;
    this.nativeFullscreen = false;
  }

  public async exitFullscreen(): Promise<void> {
    this.expandedFullscreen = false;
    if (this.nativeFullscreen) {
      this.nativeFullscreen = false;
      const fsEl = this.shadowRoot?.fullscreenElement ?? document.fullscreenElement;
      if (fsEl && typeof document.exitFullscreen === 'function') {
        try {
          await document.exitFullscreen();
        } catch {
          // Ignore exitFullscreen errors when already exited.
        }
      }
    }
  }

  private async handleDeleteDesktop(): Promise<void> {
    const desktop = this.desktop;
    if (!desktop || this.actionBusy) return;
    this.actionBusy = true;
    this.actionError = null;
    this.deleteRetryKind = null;
    let outcome: DeleteOutcome;
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(desktop.id)}`, {
        method: 'DELETE',
        authErrors: 'caller',
      });
      outcome = await classifyDeleteResponse(res, desktop.id);
    } catch {
      outcome = lostReplyOutcome();
    } finally {
      this.actionBusy = false;
    }
    if (!this.isConnected || this.desktop?.id !== desktop.id) return;
    this.applyDeleteOutcome(desktop, outcome.kind);
  }

  /**
   * Applies a Delete outcome. Only a validated terminal reply announces
   * removal. A masking outcome hides the picture and stops input before the
   * page changes, without naming the desktop. Pending cleanup stops the
   * stream (the desktop is already deleting) and keeps an explicit Retry
   * Delete; other unresolved outcomes keep the session and offer the retry.
   * The retry button itself still renders only for a current Owner/Admin.
   */
  private applyDeleteOutcome(desktop: DesktopSummary, kind: DeleteOutcomeKind): void {
    const message = deleteOutcomeMessage(kind, desktop.name);
    if (isConfirmedDelete(kind)) {
      this.teardownStream('deleted');
      showToast(message, 'neutral');
      if (this.projectId) {
        navigateTo(buildProjectDesktopsPath(this.projectId));
      }
      return;
    }
    if (masksDesktop(kind)) {
      this.terminalLoss = kind === 'access_lost' ? 'revoked' : 'unavailable';
      this.manageAccessOpen = false;
      void this.exitFullscreen();
      this.teardownStream('revoked');
      this.loadError = message;
      this.desktop = null;
      return;
    }
    if (kind === 'pending_cleanup') {
      this.teardownStream('disconnected');
    }
    this.deleteRetryKind = offersDeleteRetry(kind) ? kind : null;
    this.actionError = message;
  }

  private getKeyTrackingId(e: Pick<KeyboardEvent, 'code' | 'key'>): string {
    return e.code || e.key;
  }

  /**
   * Returns true only while the connection is still open on the same active
   * control generation where the key was originally pressed. Deliberately does
   * not drop `keyup` if `awaitingObservationAck` toggled momentarily, while
   * never permitting stale releases across a new `control_generation`.
   */
  private canSendKeyReleaseOnSameGeneration(pressedGen: number | null): boolean {
    if (pressedGen === null) return false;
    if (this.streamState !== 'connected') return false;
    if (!this.desktop || this.desktop.control_state !== 'active' || this.desktop.control_paused) {
      return false;
    }
    if (this.desktop.control_generation !== pressedGen) return false;
    if (!this.isCurrentUserActiveOperator()) return false;
    if (!this.isDrivingConnection) return false;
    return true;
  }

  private releaseAllPressedKeys(sendReleases: boolean): void {
    if (this.pressedKeys.size === 0) return;
    const heldKeysyms = Array.from(this.pressedKeys.values());
    const pressedGen = this.pressedKeysGeneration;
    this.pressedKeys.clear();
    this.pressedKeysGeneration = null;
    if (sendReleases && this.canSendKeyReleaseOnSameGeneration(pressedGen)) {
      for (const keysym of heldKeysyms) {
        this.rfbClient?.sendKeyEvent(false, keysym);
      }
    }
  }

  private handleCanvasKeyDown(e: KeyboardEvent): void {
    if (this.isFullscreen && e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      this.suppressNextEscapeKeyUp = true;
      this.handleLocalEscape();
      return;
    }
    const keysym = keyboardEventToKeysym(e);
    if (keysym === null) return;
    e.preventDefault();
    if (e.repeat) {
      return;
    }
    if (!this.canSendInput()) {
      this.blockedInputCount += 1;
      return;
    }
    const gen = this.desktop?.control_generation ?? null;
    if (this.pressedKeysGeneration !== null && this.pressedKeysGeneration !== gen) {
      this.pressedKeys.clear();
      this.pressedKeysGeneration = null;
    }
    const trackId = this.getKeyTrackingId(e);
    if (this.rfbClient?.sendKeyEvent(true, keysym)) {
      this.pressedKeys.set(trackId, keysym);
      this.pressedKeysGeneration = gen;
    }
  }

  private handleCanvasKeyUp(e: KeyboardEvent): void {
    if (e.key === 'Escape' && this.suppressNextEscapeKeyUp) {
      this.suppressNextEscapeKeyUp = false;
      e.preventDefault();
      return;
    }
    const trackId = this.getKeyTrackingId(e);
    const trackedKeysym = this.pressedKeys.get(trackId);
    const keysym = trackedKeysym ?? keyboardEventToKeysym(e);
    if (keysym === null) return;
    e.preventDefault();
    if (trackedKeysym !== undefined) {
      const pressedGen = this.pressedKeysGeneration;
      this.pressedKeys.delete(trackId);
      if (this.pressedKeys.size === 0) {
        this.pressedKeysGeneration = null;
      }
      if (this.canSendKeyReleaseOnSameGeneration(pressedGen)) {
        this.rfbClient?.sendKeyEvent(false, keysym);
      }
      return;
    }
    if (!this.canSendInput()) {
      return;
    }
    this.rfbClient?.sendKeyEvent(false, keysym);
  }

  private handleCanvasPointer(e: MouseEvent, buttonsOverride?: number): void {
    const canvas = this.canvasEl;
    if (!canvas) return;
    if (!this.canSendInput()) {
      if (e.type === 'mousedown') {
        this.blockedInputCount += 1;
      }
      return;
    }
    const rect = canvas.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return;
    const x = Math.round(((e.clientX - rect.left) / rect.width) * canvas.width);
    const y = Math.round(((e.clientY - rect.top) / rect.height) * canvas.height);
    const mask = buttonsOverride !== undefined ? buttonsOverride : e.buttons & 0x7;
    this.rfbClient?.sendPointerEvent(mask, x, y);
  }

  private renderConnectionBadge(): TemplateResult {
    if (this.streamState === 'connected') {
      return html`
        <sl-badge variant="success" data-testid="desktop-connection-state">Connected</sl-badge>
      `;
    }
    if (this.streamState === 'connecting') {
      return html`
        <sl-badge variant="neutral" data-testid="desktop-connection-state">Connecting</sl-badge>
      `;
    }
    return html`
      <sl-badge variant="danger" data-testid="desktop-connection-state">Disconnected</sl-badge>
    `;
  }

  private renderTabStatusBadge(inputEnabled: boolean, watchOnly: boolean): TemplateResult {
    if (this.streamState === 'disconnected' || this.streamState === 'error') {
      return html`
        <sl-badge variant="danger" data-testid="desktop-tab-status">Disconnected</sl-badge>
      `;
    }
    if (watchOnly) {
      return html`
        <sl-badge variant="neutral" data-testid="desktop-tab-status">Watch only</sl-badge>
      `;
    }
    if (inputEnabled) {
      return html`
        <sl-badge variant="success" data-testid="desktop-tab-status">Operating</sl-badge>
      `;
    }
    if (this.desktop?.control_state === 'transferring') {
      return html`
        <sl-badge variant="warning" data-testid="desktop-tab-status">Transferring</sl-badge>
      `;
    }
    if (this.isCaptureUnready()) {
      return html`
        <sl-badge variant="danger" data-testid="desktop-tab-status">Capture unready</sl-badge>
      `;
    }
    return html`
      <sl-badge variant="neutral" data-testid="desktop-tab-status">Observing</sl-badge>
    `;
  }

  private renderControlStateBadge(): TemplateResult {
    if (this.streamState === 'disconnected' || this.streamState === 'error') {
      return html`
        <sl-badge variant="danger" data-testid="desktop-control-state">Disconnected</sl-badge>
      `;
    }
    switch (this.desktop?.control_state) {
      case 'active':
        return html`
          <sl-badge variant="success" data-testid="desktop-control-state">Active</sl-badge>
        `;
      case 'transferring':
        return html`
          <sl-badge variant="warning" data-testid="desktop-control-state">Transferring</sl-badge>
        `;
      case 'unavailable':
        return html`
          <sl-badge variant="danger" data-testid="desktop-control-state">Unavailable</sl-badge>
        `;
      case 'paused':
      default:
        return html`
          <sl-badge variant="neutral" data-testid="desktop-control-state">Control paused</sl-badge>
        `;
    }
  }

  private renderCaptureStatusBanner(): TemplateResult | typeof nothing {
    if (!this.desktop) return nothing;
    if (this.streamState === 'disconnected' || this.streamState === 'error') {
      return html`
        <div class="status-banner danger" role="status" data-testid="desktop-capture-status">
          <sl-icon name="wifi-off"></sl-icon>
          <span>
            Stream disconnected${this.streamDetail ? ` (${this.streamDetail})` : ''}. Use Reconnect
            to rejoin as an observer.
          </span>
        </div>
      `;
    }
    if (this.isCaptureUnready()) {
      const stalled = this.hadHealthyFrame && !this.desktop.gray_screen_detected;
      return html`
        <div class="status-banner danger" role="alert" data-testid="desktop-capture-status">
          <sl-icon name="shield-exclamation"></sl-icon>
          <span>
            ${stalled
              ? 'Capture stalled — live frames stopped arriving. Blind input is blocked until capture recovers.'
              : 'Capture unready / gray screen detected — blind input is blocked until a healthy live frame arrives.'}
          </span>
        </div>
      `;
    }
    if (this.desktop.watch_only === true) {
      return html`
        <div class="status-banner info" role="status" data-testid="desktop-capture-status">
          <sl-icon name="eye"></sl-icon>
          <span>Watch only — this desktop is view-only and cannot be controlled.</span>
        </div>
      `;
    }
    if (this.desktop.control_state === 'paused' || this.desktop.control_paused) {
      return html`
        <div class="status-banner warning" role="status" data-testid="desktop-capture-status">
          <sl-icon name="pause-circle"></sl-icon>
          <span>
            Control paused — no participant is sending input. Take control explicitly to resume.
          </span>
        </div>
      `;
    }
    if (
      this.isCurrentUserActiveOperator() &&
      (this.awaitingObservationAck || !this.isObservationAckedForCurrentGeneration())
    ) {
      return html`
        <div class="status-banner info" role="status" data-testid="desktop-capture-status">
          <sl-icon name="info-circle"></sl-icon>
          <span>
            Awaiting rendered frame observation acknowledgment — input remains blocked until this
            tab paints the current refresh.
          </span>
        </div>
      `;
    }
    return html`
      <div class="status-banner" role="status" data-testid="desktop-capture-status">
        <sl-icon name="check-circle"></sl-icon>
        <span>Capture ready (${this.canvasWidth}×${this.canvasHeight})</span>
      </div>
    `;
  }

  /**
   * Explicit handoff actions for this tab: Pass (driving tab), Move Control
   * Here (same human observing elsewhere) and Ask for Control / Cancel Request
   * (another human drives). Rendered in the toolbar and, in full screen, in the
   * stage top bar.
   */
  private renderHandoffButtons(canOperateRole: boolean): TemplateResult | typeof nothing {
    if (!this.desktop || this.desktop.watch_only === true) return nothing;
    const own = this.pendingOwnRequest();
    return html`
      ${this.isDrivingHere()
        ? html`
            <sl-button
              size="small"
              variant="default"
              data-testid="desktop-pass-btn"
              ?disabled=${this.actionBusy}
              @click=${(): void => {
                if (this.passPickerOpen) {
                  this.closePassPicker();
                } else {
                  void this.openPassPicker();
                }
              }}
            >
              <sl-icon slot="prefix" name="send"></sl-icon>
              Pass control
            </sl-button>
          `
        : nothing}
      ${this.isSameHumanDrivingElsewhere()
        ? html`
            <sl-button
              size="small"
              variant="primary"
              data-testid="desktop-move-control-btn"
              ?loading=${this.actionBusy}
              @click=${(): void => {
                void this.handleMoveControlHere();
              }}
            >
              <sl-icon slot="prefix" name="box-arrow-in-right"></sl-icon>
              Move Control Here
            </sl-button>
          `
        : nothing}
      ${own
        ? html`
            <sl-button
              size="small"
              variant="warning"
              outline
              data-testid="desktop-cancel-request-btn"
              ?loading=${this.requestBusy}
              @click=${(): void => {
                void this.handleCancelRequest();
              }}
            >
              <sl-icon slot="prefix" name="x-circle"></sl-icon>
              Cancel Request
            </sl-button>
          `
        : this.canAskForControl(canOperateRole)
          ? html`
              <sl-button
                size="small"
                variant="default"
                data-testid="desktop-ask-control-btn"
                ?loading=${this.requestBusy}
                @click=${(): void => {
                  void this.handleAskForControl();
                }}
              >
                <sl-icon slot="prefix" name="bell"></sl-icon>
                Ask for Control
              </sl-button>
            `
          : nothing}
    `;
  }

  private renderRequestItem(req: DesktopControlRequest): TemplateResult {
    const name = formatPrincipalDisplayName(req.requester_display_name, 'human');
    return html`
      <div
        class="handoff-row"
        data-testid="desktop-control-request-item"
        data-request-id=${req.request_id}
      >
        <span class="handoff-row-label">
          <strong>${req.requester_tab_label || name}</strong> is asking for control
          (${formatDesktopRole(req.requester_role)})
        </span>
        <span class="handoff-actions">
          <button
            type="button"
            class="handoff-btn primary"
            data-testid="desktop-request-pass-btn"
            ?disabled=${this.requestBusy}
            @mousedown=${preventFocusSteal}
            @click=${(): void => {
              void this.handlePassToRequest(req);
            }}
          >
            Pass
          </button>
          <button
            type="button"
            class="handoff-btn"
            data-testid="desktop-request-decline-btn"
            ?disabled=${this.requestBusy}
            @mousedown=${preventFocusSteal}
            @click=${(): void => {
              void this.handleDeclineRequest(req);
            }}
          >
            Decline
          </button>
          ${this.deferredRequestIds.has(req.request_id)
            ? nothing
            : html`
                <button
                  type="button"
                  class="handoff-btn"
                  data-testid="desktop-request-later-btn"
                  @mousedown=${preventFocusSteal}
                  @click=${(): void => this.deferRequest(req)}
                >
                  Later
                </button>
              `}
        </span>
      </div>
    `;
  }

  /**
   * Driver-side request banner. It is a polite live region with plain buttons
   * that never take focus on mouse-down, so typing continues uninterrupted;
   * nothing here ever times out into a takeover.
   */
  private renderRequestBanner(): TemplateResult | typeof nothing {
    const requests = this.desktop?.control_requests ?? [];
    // Only the tab that actually drives can act on a request (Pass and
    // Decline are bound to the driving connection), so the driver's other,
    // observing tabs never show the banner.
    if (requests.length === 0 || !this.isDrivingHere()) return nothing;
    const fresh = requests.filter((r) => !this.deferredRequestIds.has(r.request_id));
    const collapsed = fresh.length === 0 && !this.requestQueueOpen;
    const shown = this.requestQueueOpen ? requests : fresh;
    return html`
      <div
        class="handoff-panel"
        role="status"
        aria-live="polite"
        data-testid="desktop-control-request-banner"
        data-collapsed=${String(collapsed)}
      >
        <div class="handoff-panel-header">
          <sl-icon name="bell"></sl-icon>
          ${collapsed
            ? html`
                <button
                  type="button"
                  class="handoff-btn"
                  data-testid="desktop-request-queue-badge"
                  aria-expanded="false"
                  @mousedown=${preventFocusSteal}
                  @click=${(): void => {
                    this.requestQueueOpen = true;
                  }}
                >
                  ${requests.length === 1
                    ? '1 request for control waiting'
                    : `${requests.length} requests for control waiting`}
                </button>
              `
            : html`
                <span>Control requests (${requests.length})</span>
                ${this.requestQueueOpen
                  ? html`
                      <button
                        type="button"
                        class="handoff-btn"
                        data-testid="desktop-request-queue-close-btn"
                        aria-expanded="true"
                        @mousedown=${preventFocusSteal}
                        @click=${(): void => {
                          this.requestQueueOpen = false;
                        }}
                      >
                        Hide
                      </button>
                    `
                  : nothing}
              `}
        </div>
        ${collapsed ? nothing : shown.map((r) => this.renderRequestItem(r))}
        ${this.requestNotice
          ? html`
              <span class="handoff-note" role="alert" data-testid="desktop-request-notice">
                ${this.requestNotice}
              </span>
            `
          : nothing}
      </div>
    `;
  }

  private renderPassPicker(): TemplateResult | typeof nothing {
    if (!this.passPickerOpen) return nothing;
    return html`
      <div class="handoff-panel" data-testid="desktop-pass-picker">
        <div class="handoff-panel-header">
          <sl-icon name="send"></sl-icon>
          <span>Pass control to</span>
        </div>
        ${this.passRecipientsLoading
          ? html`<span><sl-spinner></sl-spinner> Loading who can receive control…</span>`
          : html`
              <ul class="recipient-list" role="listbox" aria-label="Pass control to">
                ${this.passRecipients.map(
                  (r) => html`
                    <li role="presentation">
                      <button
                        type="button"
                        role="option"
                        aria-selected=${String(r.connection_id === this.passSelectedConnectionId)}
                        class="handoff-btn"
                        data-testid="desktop-pass-recipient"
                        @click=${(): void => {
                          this.passSelectedConnectionId = r.connection_id;
                        }}
                      >
                        ${r.tab_label || formatPrincipalDisplayName(r.display_name, 'human')}
                        (${formatDesktopRole(r.role)})
                      </button>
                    </li>
                  `
                )}
              </ul>
            `}
        ${this.passNotice
          ? html`
              <span class="handoff-note" role="alert" data-testid="desktop-pass-notice">
                ${this.passNotice}
              </span>
            `
          : nothing}
        <div class="handoff-actions">
          <button
            type="button"
            class="handoff-btn primary"
            data-testid="desktop-pass-submit-btn"
            ?disabled=${!this.passSelectedConnectionId ||
            this.actionBusy ||
            this.passRecipientsLoading}
            @click=${(): void => {
              void this.handlePassSubmit();
            }}
          >
            Pass control
          </button>
          <button
            type="button"
            class="handoff-btn"
            data-testid="desktop-pass-refresh-btn"
            ?disabled=${this.passRecipientsLoading}
            @click=${(): void => {
              void this.loadPassRecipients();
            }}
          >
            Refresh
          </button>
          <button
            type="button"
            class="handoff-btn"
            data-testid="desktop-pass-cancel-btn"
            @click=${(): void => this.closePassPicker()}
          >
            Cancel
          </button>
        </div>
      </div>
    `;
  }

  private renderSameHumanHint(): TemplateResult | typeof nothing {
    if (!this.isSameHumanDrivingElsewhere()) return nothing;
    const label = this.desktop?.active_operator_tab_label;
    return html`
      <div class="status-banner info" role="status" data-testid="desktop-same-human-hint">
        <sl-icon name="info-circle"></sl-icon>
        <span>
          Observing — ${label ? `you're operating in ${label}` : "you're operating in another tab"}.
          Use Move Control Here to drive from this tab.
        </span>
      </div>
    `;
  }

  private renderOwnRequestHint(): TemplateResult | typeof nothing {
    const own = this.pendingOwnRequest();
    if (!own && !this.requestNotice && this.requestOutcome) {
      return html`
        <div
          class="status-banner warning"
          role="status"
          data-testid="desktop-request-outcome"
          data-reason=${this.requestOutcome.reason}
        >
          <sl-icon name="info-circle"></sl-icon>
          <span>${this.requestOutcome.message}</span>
          <button
            type="button"
            class="handoff-btn"
            data-testid="desktop-request-outcome-dismiss-btn"
            @mousedown=${preventFocusSteal}
            @click=${(): void => {
              this.requestOutcome = null;
            }}
          >
            Dismiss
          </button>
        </div>
      `;
    }
    if (!own && !this.requestNotice) return nothing;
    if (!own) {
      return html`
        <div class="status-banner warning" role="status" data-testid="desktop-request-notice">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <span>${this.requestNotice}</span>
        </div>
      `;
    }
    return html`
      <div class="status-banner info" role="status" data-testid="desktop-own-request-hint">
        <sl-icon name="hourglass-split"></sl-icon>
        <span>
          Request sent — the current operator can pass control to this tab. You keep observing until
          then.
        </span>
      </div>
    `;
  }

  private renderControlButtons(canOperateRole: boolean): TemplateResult {
    if (!this.desktop) return html``;
    const isOccupied = this.desktop.control_state === 'active' && !this.desktop.control_paused;
    return html`
      <sl-button
        size="small"
        variant="primary"
        data-testid="desktop-take-control-btn"
        ?loading=${this.actionBusy}
        ?disabled=${!canOperateRole ||
        !this.connectionId ||
        this.streamState !== 'connected' ||
        isOccupied}
        @click=${(): void => {
          void this.handleTakeControl();
        }}
      >
        <sl-icon slot="prefix" name="play-circle"></sl-icon>
        Take Control
      </sl-button>

      <sl-button
        size="small"
        variant="warning"
        outline
        data-testid="desktop-pause-control-btn"
        ?loading=${this.actionBusy}
        ?disabled=${this.desktop.control_paused ||
        !canOperateRole ||
        !this.isCurrentUserActiveOperator()}
        @click=${(): void => {
          void this.handlePauseControl();
        }}
      >
        <sl-icon slot="prefix" name="pause-circle"></sl-icon>
        Release Control
      </sl-button>
      ${this.isFullscreen ? nothing : this.renderHandoffButtons(canOperateRole)}
    `;
  }

  override render(): TemplateResult {
    if (!this.enabled) {
      return html`<scion-page-404 data-gated-by=${DESKTOPS_FLAG}></scion-page-404>`;
    }

    const desktopsListPath = buildProjectDesktopsPath(this.projectId);
    const projectCrumb: Named = { id: this.projectId, label: this.projectName || this.projectId };
    const crumbs = [
      ...projectTrail(projectCrumb),
      { label: 'Desktops', href: desktopsListPath },
      current(this.desktop?.name || 'Desktop'),
    ];

    if (this.loading) {
      return html`
        <scion-breadcrumb .items=${crumbs}></scion-breadcrumb>
        <div class="status-banner" data-testid="desktop-viewer-loading">
          <sl-spinner></sl-spinner>
          <span>Loading desktop session…</span>
        </div>
      `;
    }

    if (this.loadError || !this.desktop) {
      const lossHeadline =
        this.terminalLoss === 'revoked'
          ? 'Desktop access removed.'
          : this.terminalLoss === 'deleted'
            ? 'This desktop is no longer available.'
            : '';
      return html`
        <scion-breadcrumb .items=${crumbs}></scion-breadcrumb>
        <div class="status-banner danger" role="alert" data-testid="desktop-viewer-error">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <span
            >${lossHeadline ? `${lossHeadline} ` : ''}${this.loadError || 'Desktop not found'}</span
          >
        </div>
        ${this.projectId
          ? html`
              <div class="error-state-actions">
                <a
                  class="return-link"
                  href=${desktopsListPath}
                  data-testid="desktop-return-to-desktops"
                >
                  <sl-icon name="arrow-left-circle"></sl-icon>
                  Return to Desktops
                </a>
              </div>
            `
          : nothing}
      `;
    }

    const myParticipant = this.getCurrentUserParticipant();
    const myRole = myParticipant?.role ?? 'viewer';
    const canOperateRole = myRole === 'owner' || myRole === 'operator';
    const canManageAccess =
      this.isAdmin || isDesktopOwner(this.getCurrentUserId(), this.desktop.participants);
    const inputEnabled = this.canSendInput();
    const watchOnly = this.desktop.watch_only === true;
    const isConnected = this.streamState === 'connected' || this.streamState === 'connecting';
    const activeParticipant = this.desktop.participants?.find(
      (p) => p.principal_id === this.desktop?.active_operator_id
    );
    const fullscreenMode = this.nativeFullscreen
      ? 'native'
      : this.expandedFullscreen
        ? 'expanded'
        : 'none';

    return html`
      <scion-breadcrumb .items=${crumbs}></scion-breadcrumb>

      <div class="viewer-header">
        <div class="viewer-title">
          <h1>${this.desktop.name}</h1>
          ${this.renderConnectionBadge()} ${this.renderTabStatusBadge(inputEnabled, watchOnly)}
          ${this.renderControlStateBadge()}
          <sl-badge variant="neutral" data-testid="desktop-my-role">
            You: ${formatDesktopRole(myRole)}
          </sl-badge>
        </div>
      </div>

      <div class="viewer-toolbar" data-testid="desktop-toolbar">
        ${isConnected
          ? html`
              <sl-button
                size="small"
                variant="default"
                data-testid="desktop-disconnect-btn"
                ?disabled=${this.actionBusy}
                @click=${(): void => {
                  void this.handleDisconnect();
                }}
              >
                <sl-icon slot="prefix" name="plug"></sl-icon>
                Disconnect
              </sl-button>
            `
          : this.terminalLoss === null
            ? html`
                <sl-button
                  size="small"
                  variant="default"
                  data-testid="desktop-reconnect-btn"
                  @click=${(): void => this.handleReconnect()}
                >
                  <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                  Reconnect
                </sl-button>
              `
            : html`
                <a
                  class="return-link"
                  href=${desktopsListPath}
                  data-testid="desktop-return-to-desktops"
                >
                  <sl-icon name="arrow-left-circle"></sl-icon>
                  Return to Desktops
                </a>
              `}
        ${watchOnly
          ? html`
              <sl-badge variant="neutral" data-testid="desktop-watch-only-indicator">
                <sl-icon name="eye"></sl-icon>
                Watch only
              </sl-badge>
            `
          : html`${this.renderControlButtons(canOperateRole)}`}

        <div class="toolbar-spacer"></div>

        ${canManageAccess
          ? html`
              <sl-button
                size="small"
                variant="danger"
                outline
                data-testid="desktop-delete-btn"
                ?loading=${this.actionBusy}
                @click=${(): void => {
                  void this.handleDeleteDesktop();
                }}
              >
                <sl-icon slot="prefix" name="trash"></sl-icon>
                ${this.deleteRetryKind ? 'Retry Delete' : 'Delete'}
              </sl-button>
            `
          : nothing}
      </div>

      <div class="status-banners">
        ${this.actionError
          ? html`
              <div class="status-banner danger" role="alert" data-testid="desktop-action-error">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${this.actionError}</span>
              </div>
            `
          : nothing}
        ${this.renderCaptureStatusBanner()}
      </div>

      <div class="viewer-layout">
        <div
          class="stage-card"
          data-testid="desktop-viewer-stage"
          data-fullscreen=${fullscreenMode}
        >
          <div class="stage-topbar">
            <div class="stage-topbar-group">
              ${this.isFullscreen ? this.renderTabStatusBadge(inputEnabled, watchOnly) : nothing}
              <span
                data-testid="desktop-input-gate-status"
                data-input-enabled=${String(inputEnabled)}
              >
                <sl-icon name="keyboard"></sl-icon>
                ${inputEnabled
                  ? 'Operating — input enabled'
                  : watchOnly
                    ? 'Watch only — observation only'
                    : this.desktop.control_state === 'transferring'
                      ? 'Transferring control — input blocked'
                      : this.isCaptureUnready()
                        ? 'Capture unready — input blocked'
                        : 'Observing — input blocked'}
              </span>
            </div>

            <div class="stage-topbar-group">
              <span data-testid="desktop-frame-counter">
                Frames painted: <span data-testid="desktop-frame-count-value"></span> · Gen
                ${this.desktop.control_generation}
              </span>

              ${this.isFullscreen && !watchOnly && inputEnabled
                ? html`
                    <sl-button
                      size="small"
                      variant="warning"
                      outline
                      data-testid="desktop-fullscreen-release-btn"
                      ?loading=${this.actionBusy}
                      @click=${(): void => {
                        void this.handlePauseControl();
                      }}
                    >
                      <sl-icon slot="prefix" name="pause-circle"></sl-icon>
                      Release Control
                    </sl-button>
                  `
                : nothing}
              ${this.isFullscreen ? this.renderHandoffButtons(canOperateRole) : nothing}
              ${this.isFullscreen
                ? html`
                    <sl-button
                      size="small"
                      variant="default"
                      data-testid="desktop-exit-fullscreen-btn"
                      @click=${(): void => {
                        void this.exitFullscreen();
                      }}
                    >
                      <sl-icon slot="prefix" name="arrows-angle-contract"></sl-icon>
                      Exit full screen
                    </sl-button>
                  `
                : html`
                    <sl-button
                      size="small"
                      variant="default"
                      data-testid="desktop-fullscreen-btn"
                      @click=${(): void => {
                        void this.enterFullscreen();
                      }}
                    >
                      <sl-icon slot="prefix" name="arrows-fullscreen"></sl-icon>
                      Full screen
                    </sl-button>
                  `}
            </div>
          </div>

          <div class="stage-notices" data-testid="desktop-stage-notices">
            ${this.renderSameHumanHint()} ${this.renderOwnRequestHint()} ${this.renderPassPicker()}
            ${this.renderRequestBanner()}
          </div>

          <div
            class="canvas-shell"
            data-testid="desktop-canvas-shell"
            data-operating=${String(inputEnabled)}
          >
            <canvas
              class="desktop-canvas"
              data-testid="desktop-canvas"
              data-input-state=${inputEnabled ? 'enabled' : 'blocked'}
              data-surface-masked=${String(this.surfaceMask !== null)}
              data-blocked-inputs=${String(this.blockedInputCount)}
              data-last-painted-seq=${String(this.lastPaintedMarker?.observation_seq ?? 0)}
              data-acked-seq=${String(this.ackedMarker?.observation_seq ?? 0)}
              tabindex="0"
              @keydown=${(e: KeyboardEvent): void => this.handleCanvasKeyDown(e)}
              @keyup=${(e: KeyboardEvent): void => this.handleCanvasKeyUp(e)}
              @blur=${(): void => this.releaseAllPressedKeys(true)}
              @mousedown=${(e: MouseEvent): void => this.handleCanvasPointer(e)}
              @mouseup=${(e: MouseEvent): void => this.handleCanvasPointer(e, 0)}
              @mousemove=${(e: MouseEvent): void => {
                if (e.buttons !== 0) this.handleCanvasPointer(e);
              }}
            ></canvas>

            ${this.surfaceMask !== null ||
            this.isCaptureUnready() ||
            this.streamState !== 'connected'
              ? html`
                  <div
                    class="canvas-overlay"
                    data-testid="desktop-canvas-overlay"
                    data-mask-reason=${this.surfaceMask ?? ''}
                  >
                    <sl-icon
                      name=${this.streamState !== 'connected' ? 'wifi-off' : 'shield-exclamation'}
                    ></sl-icon>
                    <strong>
                      ${this.streamState !== 'connected'
                        ? 'Stream disconnected'
                        : this.isCaptureUnready()
                          ? this.hadHealthyFrame && !this.desktop.gray_screen_detected
                            ? 'Capture stalled'
                            : 'Capture unready / gray screen'
                          : 'Waiting for a fresh frame'}
                    </strong>
                    <span>
                      ${this.streamState !== 'connected'
                        ? 'Pixels cleared for privacy. Reconnect to rejoin as Observing.'
                        : 'Input is disabled until a healthy live frame is rendered.'}
                    </span>
                    ${this.streamState !== 'connected' && this.terminalLoss === null
                      ? html`
                          <sl-button
                            size="small"
                            variant="primary"
                            data-testid="desktop-overlay-reconnect-btn"
                            @click=${(): void => this.handleReconnect()}
                          >
                            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                            Reconnect
                          </sl-button>
                        `
                      : nothing}
                  </div>
                `
              : nothing}
          </div>
        </div>

        <aside class="side-panel">
          <section class="panel-card" data-testid="desktop-active-operator-card">
            <h2>Active operator</h2>
            <div class="operator-summary">
              <strong data-testid="desktop-active-operator">
                ${this.desktop.active_operator_id
                  ? `${formatActiveOperatorName(this.desktop)} (${formatDesktopRole(activeParticipant?.role ?? 'operator')})`
                  : 'None — Control paused'}
              </strong>
              <span class="muted-label">
                Session gen ${this.desktop.session_generation} · Control gen
                ${this.desktop.control_generation}
              </span>
            </div>
          </section>

          <section class="panel-card" data-testid="desktop-participants">
            <div class="panel-header">
              <h2>Participants (${this.desktop.participants?.length ?? 0})</h2>
              ${canManageAccess
                ? html`
                    <sl-button
                      size="small"
                      variant="default"
                      data-testid="desktop-manage-access-btn"
                      @click=${(): void => {
                        this.manageAccessOpen = true;
                      }}
                    >
                      <sl-icon slot="prefix" name="people"></sl-icon>
                      Manage access
                    </sl-button>
                  `
                : nothing}
            </div>
            <ul class="participant-list">
              ${(this.desktop.participants ?? []).map((p) => {
                const displayName = formatPrincipalDisplayName(p.display_name, p.principal_kind);
                const isActive =
                  this.desktop?.control_state === 'active' &&
                  !this.desktop.control_paused &&
                  this.desktop.active_operator_id === p.principal_id;
                const isTransferring =
                  this.desktop?.control_state === 'transferring' &&
                  this.desktop.pending_operator_id === p.principal_id;
                const isSelf = p.principal_id === this.getCurrentUserId();
                return html`
                  <li class="participant-row" data-testid="desktop-participant-row">
                    <span class="participant-id">
                      <sl-icon name=${p.principal_kind === 'agent' ? 'robot' : 'person'}></sl-icon>
                      ${displayName}
                    </span>
                    <span class="participant-badges">
                      <sl-badge variant="neutral">${formatDesktopRole(p.role)}</sl-badge>
                      ${isActive
                        ? html`<sl-badge variant="success">Operating</sl-badge>`
                        : isTransferring
                          ? html`<sl-badge variant="warning">Transferring</sl-badge>`
                          : isSelf && this.streamState === 'connected'
                            ? html`<sl-badge variant="neutral">Observing</sl-badge>`
                            : nothing}
                    </span>
                  </li>
                `;
              })}
            </ul>
          </section>
        </aside>
      </div>

      <scion-desktop-manage-access-dialog
        .open=${this.manageAccessOpen && !this.isFullscreen}
        .projectId=${this.projectId}
        .desktop=${this.desktop}
        .currentUserId=${this.getCurrentUserId()}
        .isAdmin=${this.isAdmin}
        @manage-access-close=${(): void => {
          this.manageAccessOpen = false;
        }}
        @desktop-access-changed=${(): void => {
          void this.loadDesktop(false);
        }}
      ></scion-desktop-manage-access-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-desktop-viewer': ScionPageDesktopViewer;
  }
}
