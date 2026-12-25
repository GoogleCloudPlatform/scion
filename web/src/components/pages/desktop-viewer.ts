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

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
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
import { keyboardEventToKeysym } from '../desktop/keysym.js';
import {
  DesktopRfbClient,
  type DecodedRfbFrame,
  type RfbConnectionState,
} from '../desktop/rfb-client.js';
import {
  formatDesktopRole,
  type AckObservationPayload,
  type DesktopApiErrorBody,
  type DesktopParticipant,
  type DesktopSummary,
  type ObservationMarker,
} from '../desktop/types.js';

export type BeforeCanvasPaintHook = (marker: ObservationMarker) => Promise<void> | void;

async function readApiErrorMessage(res: Response, fallback: string): Promise<string> {
  try {
    const body = (await res.json()) as DesktopApiErrorBody;
    return body.error?.message || fallback;
  } catch {
    return fallback;
  }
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

  @state() private enabled = false;
  @state() private projectName = '';
  @state() private desktop: DesktopSummary | null = null;
  @state() private loading = true;
  @state() private loadError: string | null = null;
  @state() private actionError: string | null = null;
  @state() private actionBusy = false;

  @state() private streamState: RfbConnectionState = 'disconnected';
  @state() private streamDetail: string | null = null;
  @state() private connectionId: string | null = null;
  @state() private canvasWidth = 1024;
  @state() private canvasHeight = 768;

  @state() private paintedFrameCount = 0;
  @state() private lastPaintedMarker: ObservationMarker | null = null;
  @state() private ackedMarker: ObservationMarker | null = null;
  @state() private isDrivingConnection = false;
  @state() private awaitingObservationAck = false;
  @state() private hadHealthyFrame = false;
  @state() private blockedInputCount = 0;

  private rfbClient: DesktopRfbClient | null = null;
  private beforeCanvasPaintHook: BeforeCanvasPaintHook | null = null;
  private pollTimer: ReturnType<typeof setInterval> | null = null;
  private pendingUnmarkedPaintTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingUnmarkedFrame: DecodedRfbFrame | null = null;
  private bufferedUnmarkedFrames: DecodedRfbFrame[] = [];
  private pendingCorrelatedPaintEpoch = 0;
  private bootGeneration = 0;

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
      background: var(--scion-surface-subtle);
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
    }

    .stage-topbar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      padding: 0.5rem 0.875rem;
      border-bottom: 1px solid var(--scion-border);
      background: var(--scion-surface-subtle);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .canvas-shell {
      position: relative;
      display: flex;
      align-items: center;
      justify-content: center;
      min-height: 24rem;
      background: var(--scion-neutral-950);
    }

    canvas.desktop-canvas {
      display: block;
      max-width: 100%;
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
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      gap: 0.5rem;
      padding: 1.5rem;
      text-align: center;
      background: var(--scion-neutral-900);
      color: var(--scion-neutral-100);
      opacity: 0.92;
      pointer-events: none;
    }

    .canvas-overlay sl-icon {
      font-size: 2rem;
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
      background: var(--scion-surface-subtle);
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
    this.resolveRouteIds();
    this.enabled = isFeatureEnabled(DESKTOPS_FLAG);
    if (this.enabled) {
      void this.bootWhenEnabled();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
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

  private teardownStream(): void {
    this.bootGeneration += 1;
    this.stopPolling();
    if (this.pendingUnmarkedPaintTimer !== null) {
      clearTimeout(this.pendingUnmarkedPaintTimer);
      this.pendingUnmarkedPaintTimer = null;
    }
    this.pendingUnmarkedFrame = null;
    this.bufferedUnmarkedFrames = [];
    this.pendingCorrelatedPaintEpoch = 0;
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
        if (initial || res.status === 404 || res.status === 410) {
          this.loadError = msg;
          if (res.status === 404 || res.status === 410) {
            this.desktop = null;
            this.teardownStream();
          }
        }
        return;
      }
      const data = (await res.json()) as DesktopSummary;
      if (!this.isConnected || !this.enabled || gen !== this.bootGeneration) {
        return;
      }
      this.desktop = data;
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

    if (this.pendingUnmarkedPaintTimer !== null) {
      clearTimeout(this.pendingUnmarkedPaintTimer);
      this.pendingUnmarkedPaintTimer = null;
    }
    this.pendingUnmarkedFrame = null;
    this.bufferedUnmarkedFrames = [];
    this.pendingCorrelatedPaintEpoch = 0;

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
          this.ackedMarker = null;
          this.awaitingObservationAck = false;
          void this.loadDesktop(false);
        }
      },
      onServerInit: (init): void => {
        this.canvasWidth = init.width || 1024;
        this.canvasHeight = init.height || 768;
      },
      onConnectionId: (connId): void => {
        this.connectionId = connId;
      },
      onFrameDecoded: (frame, frameEpoch): void => {
        // Schedule paint for unmarked frames only if a correlated observation
        // marker does not immediately follow. Preserve any prior unmarked
        // frame in the post-paint buffer while a correlated refresh is pending
        // canvas paint so incremental updates are applied in order after the
        // correlated full refresh paints.
        if (this.pendingUnmarkedPaintTimer !== null) {
          clearTimeout(this.pendingUnmarkedPaintTimer);
          this.pendingUnmarkedPaintTimer = null;
          if (this.pendingCorrelatedPaintEpoch !== 0 && this.pendingUnmarkedFrame) {
            this.bufferUnmarkedFrame(this.pendingUnmarkedFrame);
          }
        }
        this.pendingUnmarkedFrame = frame;
        this.pendingUnmarkedPaintTimer = setTimeout(() => {
          this.pendingUnmarkedPaintTimer = null;
          const pending = this.pendingUnmarkedFrame;
          this.pendingUnmarkedFrame = null;
          if (!pending || !this.rfbClient?.isFrameEpochCurrent(frameEpoch)) return;
          if (this.pendingCorrelatedPaintEpoch !== 0) {
            this.bufferUnmarkedFrame(pending);
            return;
          }
          if (this.beforeCanvasPaintHook) return;
          this.paintFrameToCanvas(pending);
        }, 0);
      },
      onCorrelatedRefresh: (frame, marker, epoch): void => {
        if (this.pendingUnmarkedPaintTimer !== null) {
          clearTimeout(this.pendingUnmarkedPaintTimer);
          this.pendingUnmarkedPaintTimer = null;
        }
        this.pendingUnmarkedFrame = null;
        this.bufferedUnmarkedFrames = [];
        this.pendingCorrelatedPaintEpoch = epoch;
        void this.paintAndAcknowledge(frame, marker, epoch);
      },
    });
    this.rfbClient.connect(streamUrl);
  }

  private bufferUnmarkedFrame(frame: DecodedRfbFrame): void {
    const isFullFrame =
      frame.rects.length === 1 &&
      frame.rects[0].x === 0 &&
      frame.rects[0].y === 0 &&
      frame.rects[0].width === frame.width &&
      frame.rects[0].height === frame.height;
    if (isFullFrame) {
      this.bufferedUnmarkedFrames = [frame];
      return;
    }
    if (this.bufferedUnmarkedFrames.length >= 64) {
      this.bufferedUnmarkedFrames.shift();
    }
    this.bufferedUnmarkedFrames.push(frame);
  }

  private paintFrameToCanvas(frame: DecodedRfbFrame): void {
    const canvas = this.canvasEl;
    if (!canvas) return;
    if (canvas.width !== frame.width || canvas.height !== frame.height) {
      canvas.width = frame.width;
      canvas.height = frame.height;
      this.canvasWidth = frame.width;
      this.canvasHeight = frame.height;
    }
    const ctx = canvas.getContext('2d');
    if (!ctx) return;
    for (const rect of frame.rects) {
      if (rect.width === 0 || rect.height === 0) continue;
      const imageData = ctx.createImageData(rect.width, rect.height);
      imageData.data.set(rect.rgba);
      ctx.putImageData(imageData, rect.x, rect.y);
    }
    this.paintedFrameCount += 1;
  }

  /**
   * Decodes & paints `frame` onto `<canvas>` FIRST, and ONLY AFTER canvas
   * paint completes (and `epoch` is still current) sends the authenticated
   * correlated acknowledgment to `POST /api/v1/desktops/{id}/control/ack-observation`.
   */
  private async paintAndAcknowledge(
    frame: DecodedRfbFrame,
    marker: ObservationMarker,
    epoch: number
  ): Promise<void> {
    this.awaitingObservationAck = true;
    try {
      if (this.beforeCanvasPaintHook) {
        await this.beforeCanvasPaintHook(marker);
      }
      if (!this.rfbClient?.isRenderEpochCurrent(epoch)) {
        return;
      }

      // Ensure `<canvas>` is rendered before painting.
      await this.updateComplete;
      if (!this.rfbClient?.isRenderEpochCurrent(epoch)) {
        return;
      }

      this.paintFrameToCanvas(frame);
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
      this.lastPaintedMarker = marker;
      this.hadHealthyFrame = true;

      if (!this.rfbClient?.isRenderEpochCurrent(epoch)) {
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
      if (!this.rfbClient?.isRenderEpochCurrent(epoch)) {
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
        if (!this.rfbClient?.isRenderEpochCurrent(epoch)) {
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
      if (this.rfbClient?.isRenderEpochCurrent(epoch)) {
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
    if (this.isCaptureUnready()) return false;
    if (!this.isCurrentUserActiveOperator()) return false;
    if (!this.isDrivingConnection) return false;
    if (this.awaitingObservationAck) return false;
    if (!this.isObservationAckedForCurrentGeneration()) return false;
    return true;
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
    } catch (err) {
      this.actionError = err instanceof Error ? err.message : 'Failed to pause control';
    } finally {
      this.actionBusy = false;
    }
  }

  private handleReconnect(): void {
    // Reconnect reopens the stream strictly as an observer without auto-claiming control.
    this.connectStream();
  }

  private async handleDeleteDesktop(): Promise<void> {
    if (!this.desktop || this.actionBusy) return;
    this.actionBusy = true;
    this.actionError = null;
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(this.desktop.id)}`, {
        method: 'DELETE',
        authErrors: 'caller',
      });
      if (!res.ok && res.status !== 404 && res.status !== 410) {
        this.actionError = await readApiErrorMessage(
          res,
          `Failed to delete desktop (${res.status})`
        );
        return;
      }
      this.teardownStream();
      showToast(`Deleted desktop "${this.desktop.name}"`, 'neutral');
      if (this.projectId) {
        navigateTo(buildProjectDesktopsPath(this.projectId));
      }
    } catch (err) {
      this.actionError = err instanceof Error ? err.message : 'Failed to delete desktop';
    } finally {
      this.actionBusy = false;
    }
  }

  private handleCanvasKeyDown(e: KeyboardEvent): void {
    const keysym = keyboardEventToKeysym(e);
    if (keysym === null) return;
    e.preventDefault();
    if (!this.canSendInput()) {
      this.blockedInputCount += 1;
      return;
    }
    this.rfbClient?.sendKeyEvent(true, keysym);
  }

  private handleCanvasKeyUp(e: KeyboardEvent): void {
    const keysym = keyboardEventToKeysym(e);
    if (keysym === null) return;
    e.preventDefault();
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

  override render(): TemplateResult {
    if (!this.enabled) {
      return html`<scion-page-404 data-gated-by=${DESKTOPS_FLAG}></scion-page-404>`;
    }

    const projectCrumb: Named = { id: this.projectId, label: this.projectName || this.projectId };
    const crumbs = [
      ...projectTrail(projectCrumb),
      { label: 'Desktops', href: buildProjectDesktopsPath(this.projectId) },
      current(this.desktop?.name || this.desktopId),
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
      return html`
        <scion-breadcrumb .items=${crumbs}></scion-breadcrumb>
        <div class="status-banner danger" role="alert" data-testid="desktop-viewer-error">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <span>${this.loadError || 'Desktop not found'}</span>
        </div>
      `;
    }

    const myParticipant = this.getCurrentUserParticipant();
    const myRole = myParticipant?.role ?? 'viewer';
    const canOperateRole = myRole === 'owner' || myRole === 'operator';
    const inputEnabled = this.canSendInput();
    const activeParticipant = this.desktop.participants?.find(
      (p) => p.principal_id === this.desktop?.active_operator_id
    );

    return html`
      <scion-breadcrumb .items=${crumbs}></scion-breadcrumb>

      <div class="viewer-header">
        <div class="viewer-title">
          <h1>${this.desktop.name}</h1>
          ${this.renderControlStateBadge()}
          <sl-badge variant="neutral" data-testid="desktop-my-role">
            You: ${formatDesktopRole(myRole)}
          </sl-badge>
        </div>
      </div>

      <div class="viewer-toolbar" data-testid="desktop-toolbar">
        <sl-button
          size="small"
          variant="default"
          data-testid="desktop-watch-btn"
          ?disabled=${this.streamState === 'connected' || this.streamState === 'connecting'}
          @click=${(): void => this.connectStream()}
        >
          <sl-icon slot="prefix" name="eye"></sl-icon>
          Watch
        </sl-button>

        <sl-button
          size="small"
          variant="primary"
          data-testid="desktop-take-control-btn"
          ?loading=${this.actionBusy}
          ?disabled=${!canOperateRole || !this.connectionId || this.streamState !== 'connected'}
          @click=${(): void => {
            void this.handleTakeControl();
          }}
        >
          <sl-icon slot="prefix" name="play-circle"></sl-icon>
          Take control
        </sl-button>

        <sl-button
          size="small"
          variant="warning"
          outline
          data-testid="desktop-pause-control-btn"
          ?loading=${this.actionBusy}
          ?disabled=${this.desktop.control_paused || !canOperateRole}
          @click=${(): void => {
            void this.handlePauseControl();
          }}
        >
          <sl-icon slot="prefix" name="pause-circle"></sl-icon>
          Pause control
        </sl-button>

        <sl-button
          size="small"
          variant="default"
          data-testid="desktop-reconnect-btn"
          @click=${(): void => this.handleReconnect()}
        >
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Reconnect
        </sl-button>

        <div class="toolbar-spacer"></div>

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
          Delete
        </sl-button>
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
        <div class="stage-card">
          <div class="stage-topbar">
            <span
              data-testid="desktop-input-gate-status"
              data-input-enabled=${String(inputEnabled)}
            >
              <sl-icon name="keyboard"></sl-icon>
              ${inputEnabled
                ? 'Input enabled (observation acknowledged)'
                : 'Input blocked (observer / paused / unready)'}
            </span>
            <span data-testid="desktop-frame-counter">
              Frames painted: ${this.paintedFrameCount} · Gen ${this.desktop.control_generation}
            </span>
          </div>

          <div class="canvas-shell">
            <canvas
              class="desktop-canvas"
              data-testid="desktop-canvas"
              data-input-state=${inputEnabled ? 'enabled' : 'blocked'}
              data-blocked-inputs=${String(this.blockedInputCount)}
              data-last-painted-seq=${String(this.lastPaintedMarker?.observation_seq ?? 0)}
              data-acked-seq=${String(this.ackedMarker?.observation_seq ?? 0)}
              width=${this.canvasWidth}
              height=${this.canvasHeight}
              tabindex="0"
              @keydown=${(e: KeyboardEvent): void => this.handleCanvasKeyDown(e)}
              @keyup=${(e: KeyboardEvent): void => this.handleCanvasKeyUp(e)}
              @mousedown=${(e: MouseEvent): void => this.handleCanvasPointer(e)}
              @mouseup=${(e: MouseEvent): void => this.handleCanvasPointer(e, 0)}
              @mousemove=${(e: MouseEvent): void => {
                if (e.buttons !== 0) this.handleCanvasPointer(e);
              }}
            ></canvas>

            ${this.isCaptureUnready() || this.streamState !== 'connected'
              ? html`
                  <div class="canvas-overlay" data-testid="desktop-canvas-overlay">
                    <sl-icon
                      name=${this.streamState !== 'connected' ? 'wifi-off' : 'shield-exclamation'}
                    ></sl-icon>
                    <strong>
                      ${this.streamState !== 'connected'
                        ? 'Stream disconnected'
                        : this.hadHealthyFrame && !this.desktop.gray_screen_detected
                          ? 'Capture stalled'
                          : 'Capture unready / gray screen'}
                    </strong>
                    <span>Input is disabled until a healthy live frame is rendered.</span>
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
                  ? `${this.desktop.active_operator_id} (${formatDesktopRole(activeParticipant?.role ?? 'operator')})`
                  : 'None — Control paused'}
              </strong>
              <span class="muted-label">
                Session gen ${this.desktop.session_generation} · Control gen
                ${this.desktop.control_generation}
              </span>
              <span class="connection-meta" data-testid="desktop-connection-id">
                Tab connection: ${this.connectionId ?? 'connecting…'}
              </span>
            </div>
          </section>

          <section class="panel-card" data-testid="desktop-participants">
            <h2>Participants (${this.desktop.participants?.length ?? 0})</h2>
            <ul class="participant-list">
              ${(this.desktop.participants ?? []).map((p) => {
                const isActive =
                  this.desktop?.control_state === 'active' &&
                  this.desktop.active_operator_id === p.principal_id;
                return html`
                  <li class="participant-row" data-testid="desktop-participant-row">
                    <span class="participant-id">
                      <sl-icon name=${p.principal_kind === 'agent' ? 'robot' : 'person'}></sl-icon>
                      ${p.principal_id}
                    </span>
                    <span class="participant-badges">
                      <sl-badge variant="neutral">${formatDesktopRole(p.role)}</sl-badge>
                      ${isActive ? html`<sl-badge variant="success">Active</sl-badge>` : nothing}
                    </span>
                  </li>
                `;
              })}
            </ul>
          </section>
        </aside>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-desktop-viewer': ScionPageDesktopViewer;
  }
}
