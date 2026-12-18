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
 * Private MCP client OAuth review page (`/agents/:id/mcp-auth`, ptone/scion#10066).
 *
 * Gated behind the `hub.mcp_client_auth` experiment (design.md §2–§4).
 *
 * Security invariants:
 * - Authorization URLs returned by `POST .../authorization-link` are opened
 *   immediately via `window.open(url, '_blank', 'noopener,noreferrer')` and are
 *   never stored in component state, DOM attributes, storage, or console logs.
 * - Authorization destination and requested scope are displayed only when
 *   reported by the server; unknown values are shown as `Unknown`, never invented.
 * - `authorized` ("Account connected; check connection to verify access") is
 *   kept strictly distinct from `ready`, and `ready` reverts to
 *   "Previously verified; check again" once `expires_at` passes.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import { chatDraftStorageKey, seedChatDraft } from '../../client/chat-drafts.js';
import { buildAgentDMKey, chatConversationPath } from '../../client/chat-routes.js';
import {
  MCP_AUTH_POLL_INTERVAL_MS,
  McpAuthApiError,
  buildMcpAuthContinuationDraft,
  buildTunnelCommand,
  cancelMcpAuthAttempt,
  checkMcpAuthAttempt,
  createMcpAuthAttempt,
  describeMcpAuthError,
  describeMcpAuthIneligibleReason,
  evaluateMcpAuthSupport,
  fetchMcpAuthAuthorizationLink,
  generateRequestId,
  getMcpAuthAttempt,
  isActivePollingState,
  isAttemptReadyFresh,
  isTerminalMcpAuthState,
  listMcpAuthAttempts,
  listMcpAuthServers,
  parseMcpAuthReturnContext,
  selectCurrentMcpAuthAttempt,
  type McpAuthAttempt,
  type McpAuthAttemptState,
  type McpAuthErrorCode,
  type McpAuthReturnContext,
  type McpAuthServerInfo,
  type McpAuthUnsupportedReason,
} from '../../client/mcp-auth.js';
import { navigateTo, openInNewTab, stripBasePath } from '../../client/navigation.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import { stateManager } from '../../client/state.js';
import type { Agent } from '../../shared/types.js';
import { FEATURE_FLAGS_CHANGED_EVENT, mcpClientAuthEnabled } from '../../utils/feature-flags.js';
import { formatInstantWithZone } from '../../utils/time.js';
import './not-found.js';

interface InlineErrorState {
  code?: string;
  title: string;
  detail: string;
}

@customElement('scion-page-agent-mcp-auth')
export class ScionPageAgentMcpAuth extends LitElement {
  /** Agent ID from route `/agents/:id/mcp-auth` (overridable in tests). */
  @property({ type: String })
  agentId = '';

  @state()
  private featureEnabled = mcpClientAuthEnabled();

  @state()
  private loadingAgent = true;

  @state()
  private agentLoadError: string | null = null;

  @state()
  private agent: Agent | null = null;

  @state()
  private servers: McpAuthServerInfo[] = [];

  @state()
  private loadingServers = false;

  @state()
  private serversLoadError = false;

  @state()
  private selectedServerName: string | null = null;

  @state()
  private attempt: McpAuthAttempt | null = null;

  /** Safe metadata reported by `/authorization-link` (never stores the URL). */
  @state()
  private authHost: string | null = null;

  /** Safe metadata reported by `/authorization-link` (never stores the URL). */
  @state()
  private requestedScope: string | null = null;

  @state()
  private actionPending:
    | 'connect'
    | 'open-link'
    | 'check'
    | 'recheck'
    | 'cancel'
    | 'cancel-retry'
    | null = null;

  @state()
  private inlineError: InlineErrorState | null = null;

  @state()
  private authorizationOpened = false;

  @state()
  private restoringAttempt = false;

  @state()
  private restoreError = false;

  @state()
  private restoredFromReload = false;

  @state()
  private copiedTunnelCmd = false;

  @state()
  private freshnessTick = 0;

  private returnContext: McpAuthReturnContext = {
    returnTo: null,
    conversationKey: null,
    attemptId: null,
    serverName: null,
  };

  private pollTimer: ReturnType<typeof setTimeout> | null = null;
  private freshnessTimer: ReturnType<typeof setTimeout> | null = null;
  private copyResetTimer: ReturnType<typeof setTimeout> | null = null;
  private pollInFlight = false;
  private destroyed = false;

  private readonly onFeatureFlagsChanged = (): void => {
    const next = mcpClientAuthEnabled();
    if (next !== this.featureEnabled) {
      this.featureEnabled = next;
      if (next && !this.agent && !this.loadingAgent) {
        void this.loadAgent();
      } else if (!next) {
        this.stopPolling();
        this.clearFreshnessTimer();
      }
    }
  };

  static override styles = css`
    :host {
      display: block;
    }

    .page {
      max-width: 48rem;
      margin: 0 auto;
      padding: 1.5rem 1.25rem 2.5rem;
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .top-bar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
    }

    .eyebrow {
      font-size: var(--scion-font-size-xs);
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.05em;
      color: var(--scion-text-muted);
    }

    h2 {
      margin: 0.25rem 0 0;
      font-size: var(--scion-font-size-2xl);
      color: var(--scion-text);
    }

    h3 {
      margin: 0;
      font-size: var(--scion-font-size-base);
      color: var(--scion-text);
    }

    p {
      margin: 0;
      font-size: var(--scion-font-size-sm);
      line-height: 1.55;
      color: var(--scion-text);
    }

    .muted {
      color: var(--scion-text-muted);
      font-size: var(--scion-font-size-sm);
    }

    .card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem 1.5rem;
      display: flex;
      flex-direction: column;
      gap: 0.9rem;
    }

    .steps {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      align-items: center;
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-muted);
    }

    .step {
      padding: 0.25rem 0.6rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
    }

    .step.active {
      border-color: var(--scion-primary);
      color: var(--scion-primary);
      font-weight: 600;
    }

    .step.done {
      border-color: var(--scion-status-success);
      color: var(--scion-status-success);
      font-weight: 600;
    }

    .kv-list {
      border-top: 1px solid var(--scion-border);
      border-bottom: 1px solid var(--scion-border);
    }

    .kv-row {
      display: flex;
      justify-content: space-between;
      align-items: baseline;
      gap: 1rem;
      padding: 0.55rem 0;
      border-bottom: 1px solid var(--scion-border-subtle);
      font-size: var(--scion-font-size-sm);
    }

    .kv-row:last-child {
      border-bottom: none;
    }

    .kv-key {
      color: var(--scion-text-muted);
      flex-shrink: 0;
    }

    .kv-val {
      font-weight: 600;
      color: var(--scion-text);
      text-align: right;
      word-break: break-word;
    }

    .kv-unknown {
      font-weight: 400;
      color: var(--scion-text-muted);
      font-style: italic;
    }

    .callout {
      border-left: 3px solid var(--scion-primary);
      background: var(--scion-bg-subtle);
      padding: 0.8rem 1rem;
      border-radius: var(--scion-radius-sm);
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      font-size: var(--scion-font-size-sm);
      color: var(--scion-text);
    }

    .callout-warning {
      border-left-color: var(--scion-status-warning);
    }

    .callout-danger {
      border-left-color: var(--scion-status-danger);
    }

    .callout-success {
      border-left-color: var(--scion-status-success);
    }

    .callout-header {
      display: flex;
      align-items: center;
      gap: 0.45rem;
      font-weight: 600;
    }

    .command-box {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      padding: 0.55rem 0.75rem;
      font-family: var(--scion-font-mono);
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text);
      overflow-x: auto;
    }

    .command-box code {
      white-space: nowrap;
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.6rem;
      align-items: center;
    }

    .progress-row {
      display: flex;
      align-items: center;
      gap: 0.85rem;
      padding: 0.35rem 0;
    }

    .status-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .error-code {
      font-family: var(--scion-font-mono);
      font-size: var(--scion-font-size-xs);
      padding: 0.1rem 0.4rem;
      border-radius: var(--scion-radius-sm);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      color: var(--scion-text-muted);
    }

    .loading-box {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 2rem 0;
      color: var(--scion-text-muted);
    }

    .continuation-draft {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      padding: 0.6rem 0.75rem;
      font-size: var(--scion-font-size-sm);
      color: var(--scion-text);
    }

    .server-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .server-row {
      width: 100%;
      text-align: left;
      font: inherit;
      color: var(--scion-text);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      padding: 0.75rem 0.9rem;
      display: flex;
      flex-direction: column;
      gap: 0.35rem;
      cursor: pointer;
    }

    .server-row:hover:not(:disabled) {
      border-color: var(--scion-primary);
    }

    .server-row:disabled {
      opacity: 0.65;
      cursor: not-allowed;
    }

    .server-row.selected {
      border-color: var(--scion-primary);
      background: var(--scion-bg-subtle);
    }

    .server-row.ineligible {
      cursor: default;
      opacity: 0.8;
      background: var(--scion-bg-subtle);
    }

    .server-row-top {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .server-row-title {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .server-name {
      font-weight: 600;
      font-size: var(--scion-font-size-sm);
      color: var(--scion-text);
    }

    .server-url {
      font-family: var(--scion-font-mono);
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-muted);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .server-ineligible-reason {
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-muted);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    this.destroyed = false;
    this.featureEnabled = mcpClientAuthEnabled();
    this.returnContext = parseMcpAuthReturnContext(window.location.search);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);

    if (!this.agentId) {
      this.agentId = this.extractAgentIdFromPath();
    }

    if (this.featureEnabled) {
      void this.loadAgent();
    } else {
      this.loadingAgent = false;
    }
  }

  override disconnectedCallback(): void {
    this.destroyed = true;
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    this.stopPolling();
    this.clearFreshnessTimer();
    if (this.copyResetTimer !== null) {
      clearTimeout(this.copyResetTimer);
      this.copyResetTimer = null;
    }
    super.disconnectedCallback();
  }

  private extractAgentIdFromPath(): string {
    const match = stripBasePath(window.location.pathname).match(/^\/agents\/([^/]+)\/mcp-auth$/);
    return match?.[1] ? decodeURIComponent(match[1]) : '';
  }

  private async loadAgent(): Promise<void> {
    if (!this.agentId) {
      this.loadingAgent = false;
      this.agentLoadError = 'Invalid agent route.';
      return;
    }
    this.loadingAgent = true;
    this.agentLoadError = null;
    try {
      const res = await apiFetch(`/api/v1/agents/${encodeURIComponent(this.agentId)}`, {
        method: 'GET',
        suppressAccessDeniedToast: true,
        authErrors: 'caller',
      });
      if (this.destroyed) return;
      if (res.status === 404 || res.status === 403) {
        this.agentLoadError =
          'This agent could not be found or you do not have permission to manage its MCP authorization.';
        this.agent = null;
        return;
      }
      if (!res.ok) {
        this.agentLoadError = 'Unable to load agent details. Please try again.';
        this.agent = null;
        return;
      }
      const data = (await res.json()) as Agent | { agent?: Agent };
      const loaded = 'agent' in data && data.agent ? data.agent : (data as Agent);
      this.agent = loaded;
      dispatchPageTitle(this, `MCP Authorization — ${loaded.name || loaded.slug || this.agentId}`);
      await this.loadServersAndRestoreAttempt();
    } catch {
      if (!this.destroyed) {
        this.agentLoadError = 'Unable to reach the Hub to load agent details.';
        this.agent = null;
      }
    } finally {
      if (!this.destroyed) {
        this.loadingAgent = false;
      }
    }
  }

  private resolveCurrentUserId(): string {
    const fromState = stateManager.getCurrentUserId();
    if (fromState) return fromState;
    const fromWindow = (window as { __SCION_DATA__?: { user?: { id?: string } } }).__SCION_DATA__
      ?.user?.id;
    return fromWindow ?? '';
  }

  private get unsupportedReason(): McpAuthUnsupportedReason | null {
    return evaluateMcpAuthSupport(this.agent, this.resolveCurrentUserId());
  }

  private selectInitialServer(servers: McpAuthServerInfo[]): string | null {
    const requested = this.returnContext.serverName;
    if (requested) {
      const match = servers.find((s) => s.name === requested);
      if (match) {
        return match.eligible ? match.name : null;
      }
    }
    const activeServer = servers.find(
      (s) => s.eligible && s.latest_attempt && !isTerminalMcpAuthState(s.latest_attempt.state)
    );
    if (activeServer) return activeServer.name;
    const eligible = servers.filter((s) => s.eligible);
    if (eligible.length >= 1) {
      return eligible[0].name;
    }
    return null;
  }

  private async loadServersAndRestoreAttempt(): Promise<void> {
    if (!this.agentId || this.destroyed) return;
    const unsupported = this.unsupportedReason;
    if (unsupported?.code === 'non_creator' || unsupported?.code === 'no_attach_permission') {
      return;
    }

    this.loadingServers = true;
    this.serversLoadError = false;
    try {
      const servers = await listMcpAuthServers(this.agentId);
      if (this.destroyed) return;
      this.servers = servers;
    } catch (err) {
      if (this.destroyed) return;
      if (err instanceof McpAuthApiError && err.status === 404) {
        this.servers = [];
      } else {
        this.serversLoadError = true;
        this.setErrorFromApi(err);
      }
    } finally {
      if (!this.destroyed) {
        this.loadingServers = false;
      }
    }

    if (this.returnContext.attemptId) {
      const restored = await this.restoreSavedAttempt();
      if (this.destroyed) return;
      if (restored && this.attempt) {
        this.selectedServerName = this.attempt.server_name;
        return;
      }
    }

    this.selectedServerName = this.selectInitialServer(this.servers);
    if (this.selectedServerName) {
      await this.restoreSavedAttempt();
    }
  }

  private handleSelectServer(name: string): void {
    if (this.actionPending !== null || name === this.selectedServerName) return;
    const target = this.servers.find((s) => s.name === name);
    if (!target || !target.eligible) return;

    this.stopPolling();
    this.clearFreshnessTimer();
    this.selectedServerName = name;
    this.attempt = null;
    this.authHost = null;
    this.requestedScope = null;
    this.authorizationOpened = false;
    this.inlineError = null;
    this.restoredFromReload = false;
    this.restoreError = false;
    void this.restoreSavedAttempt();
  }

  /**
   * Restores the creator-owned current attempt on mount/reload via
   * `GET /api/v1/agents/{id}/mcp-auth/attempts?server_name=<selected>`
   * (or explicit `?attempt=<id>`), never silently starting a second login
   * or storing attempt state in browser storage.
   *
   * Returns true if an attempt was restored. Only `404` is treated as benign
   * (no attempt / experiment disabled); `405` and other `4xx/5xx` errors are
   * surfaced explicitly so the page never renders a misleading idle Connect
   * button that would fail with `409`.
   */
  private async restoreSavedAttempt(): Promise<boolean> {
    if (!this.agentId || this.destroyed) return false;
    const unsupported = this.unsupportedReason;
    if (unsupported?.code === 'non_creator' || unsupported?.code === 'no_attach_permission') {
      return false;
    }
    const targetServer = this.selectedServerName;
    if (!this.returnContext.attemptId && !targetServer) {
      return false;
    }

    this.restoringAttempt = true;
    this.restoreError = false;
    this.inlineError = null;
    try {
      let current: McpAuthAttempt | null = null;
      if (this.returnContext.attemptId && !targetServer) {
        current = await getMcpAuthAttempt(this.agentId, this.returnContext.attemptId);
      } else if (targetServer) {
        const attempts = await listMcpAuthAttempts(this.agentId, targetServer);
        current = selectCurrentMcpAuthAttempt(attempts);
      }
      if (this.destroyed || !current) return false;
      // Ignore stale responses if the user switched servers while the request was in flight.
      if (targetServer && this.selectedServerName !== targetServer) return false;
      this.restoredFromReload = !isTerminalMcpAuthState(current.state) || current.state === 'ready';
      this.applyAttemptUpdate(current);
      return true;
    } catch (err) {
      if (this.destroyed) return false;
      if (err instanceof McpAuthApiError && err.status === 404) {
        return false;
      }
      // Surface 405, 403, 410, 5xx, and network failures explicitly rather than
      // falling back to an idle Connect state that can fail with 409.
      this.restoreError = true;
      this.setErrorFromApi(err);
      return false;
    } finally {
      if (!this.destroyed) {
        this.restoringAttempt = false;
      }
    }
  }

  private get selectedServer(): McpAuthServerInfo | null {
    if (!this.selectedServerName) return null;
    return this.servers.find((s) => s.name === this.selectedServerName) ?? null;
  }

  private get effectiveServerName(): string | null {
    return this.attempt?.server_name || this.selectedServerName || null;
  }

  private get effectiveCallbackPort(): number {
    if (this.attempt?.callback_port && this.attempt.callback_port > 0) {
      return this.attempt.callback_port;
    }
    if (this.selectedServer?.callback_port && this.selectedServer.callback_port > 0) {
      return this.selectedServer.callback_port;
    }
    return 0;
  }

  private get validatedTunnelCommand(): string | null {
    const slug = this.agent?.slug || this.agent?.name;
    return buildTunnelCommand(slug, this.effectiveCallbackPort);
  }

  private get displayAgentLabel(): string {
    if (!this.agent) return this.agentId || 'Unknown';
    if (this.agent.name && this.agent.slug && this.agent.name !== this.agent.slug) {
      return `${this.agent.name} (${this.agent.slug})`;
    }
    return this.agent.name || this.agent.slug || this.agent.id;
  }

  private applyAttemptUpdate(next: McpAuthAttempt): void {
    this.attempt = next;
    if (next.state === 'failed' || next.state === 'cancelled' || next.state === 'expired') {
      this.stopPolling();
      this.clearFreshnessTimer();
      return;
    }
    if (next.state === 'ready') {
      this.stopPolling();
      this.scheduleFreshnessTimer(next);
      return;
    }
    this.clearFreshnessTimer();
    if (isActivePollingState(next.state)) {
      this.schedulePoll();
    } else {
      // `authorized` and `verification_failed` wait for explicit human action.
      this.stopPolling();
    }
  }

  private schedulePoll(): void {
    this.stopPolling();
    if (this.destroyed || !this.attempt || !isActivePollingState(this.attempt.state)) {
      return;
    }
    this.pollTimer = setTimeout(() => {
      this.pollTimer = null;
      void this.pollAttemptOnce();
    }, MCP_AUTH_POLL_INTERVAL_MS);
  }

  private stopPolling(): void {
    if (this.pollTimer !== null) {
      clearTimeout(this.pollTimer);
      this.pollTimer = null;
    }
  }

  private scheduleFreshnessTimer(attempt: McpAuthAttempt): void {
    this.clearFreshnessTimer();
    const expiresMs = Date.parse(attempt.expires_at);
    if (!Number.isFinite(expiresMs)) return;
    const delay = expiresMs - Date.now();
    if (delay <= 0) {
      this.freshnessTick++;
      return;
    }
    // Cap timeout at 24h to avoid 32-bit timer overflow.
    const clampedDelay = Math.min(delay + 250, 24 * 60 * 60 * 1000);
    this.freshnessTimer = setTimeout(() => {
      this.freshnessTimer = null;
      this.freshnessTick++;
    }, clampedDelay);
  }

  private clearFreshnessTimer(): void {
    if (this.freshnessTimer !== null) {
      clearTimeout(this.freshnessTimer);
      this.freshnessTimer = null;
    }
  }

  private async pollAttemptOnce(): Promise<void> {
    if (this.destroyed || this.pollInFlight || !this.attempt || !this.agentId) {
      return;
    }
    const targetId = this.attempt.id;
    this.pollInFlight = true;
    try {
      const updated = await getMcpAuthAttempt(this.agentId, targetId);
      if (this.destroyed) return;
      // Ignore stale poll responses if the user started a newer attempt.
      if (this.attempt?.id !== targetId) return;
      this.inlineError = null;
      this.applyAttemptUpdate(updated);
    } catch (err) {
      if (this.destroyed) return;
      if (err instanceof McpAuthApiError) {
        if (err.status === 404 || err.status === 403 || err.status === 410) {
          this.stopPolling();
          this.setErrorFromApi(err);
          return;
        }
      }
      // Transient network/server errors keep polling while active.
      if (this.attempt && isActivePollingState(this.attempt.state)) {
        this.schedulePoll();
      }
    } finally {
      this.pollInFlight = false;
    }
  }

  private setErrorFromApi(err: unknown): void {
    if (err instanceof McpAuthApiError) {
      if (err.boundedCode) {
        const desc = describeMcpAuthError(err.boundedCode, this.effectiveServerName);
        this.inlineError = {
          code: err.boundedCode,
          title: desc.title,
          detail: desc.detail,
        };
        return;
      }
      if (err.status === 404) {
        this.inlineError = {
          title: 'MCP authorization unavailable',
          detail:
            'This agent or attempt could not be accessed. Confirm the experiment is enabled and you are the agent creator with attach permission.',
        };
        return;
      }
      if (err.status === 405) {
        this.inlineError = {
          ...(err.code ? { code: err.code } : {}),
          title: 'Attempt restore unavailable',
          detail:
            'The Hub rejected loading MCP authorization attempts (HTTP 405). Reload recovery is unavailable until the Hub supports listing attempts.',
        };
        return;
      }
      if (err.status === 403) {
        this.inlineError = {
          code: 'permission_revoked',
          title: 'Permission denied',
          detail:
            err.message || 'You do not have permission to manage MCP authorization for this agent.',
        };
        return;
      }
      this.inlineError = {
        ...(err.code ? { code: err.code } : {}),
        title: 'Request failed',
        detail: err.message || 'Unable to complete the MCP authorization request.',
      };
      return;
    }
    this.inlineError = {
      title: 'Network error',
      detail: 'Unable to reach the Hub. Check your connection and try again.',
    };
  }

  private async handleStartAttempt(mode: 'login' | 'check'): Promise<void> {
    const serverName = this.selectedServerName;
    if (!this.agentId || !serverName || this.actionPending) return;
    if (this.selectedServer && !this.selectedServer.eligible) return;
    this.stopPolling();
    this.clearFreshnessTimer();
    this.actionPending = mode === 'login' ? 'connect' : 'recheck';
    this.inlineError = null;
    this.restoredFromReload = false;
    if (mode === 'login') {
      this.authHost = null;
      this.requestedScope = null;
      this.authorizationOpened = false;
    }
    try {
      const created = await createMcpAuthAttempt(this.agentId, {
        serverName,
        requestId: generateRequestId(),
        mode,
      });
      if (this.destroyed) return;
      this.applyAttemptUpdate(created);
    } catch (err) {
      if (!this.destroyed) {
        if (err instanceof McpAuthApiError && err.status === 409) {
          const restored = await this.restoreSavedAttempt();
          if (this.destroyed) return;
          if (!restored && !this.inlineError) {
            this.setErrorFromApi(err);
          }
        } else {
          this.setErrorFromApi(err);
        }
      }
    } finally {
      if (!this.destroyed) {
        this.actionPending = null;
      }
    }
  }

  private async handleOpenAuthorization(): Promise<void> {
    if (!this.agentId || !this.attempt || this.actionPending) return;
    this.actionPending = 'open-link';
    this.inlineError = null;
    try {
      const link = await fetchMcpAuthAuthorizationLink(
        this.agentId,
        this.attempt.id,
        this.attempt.version
      );
      if (this.destroyed) return;
      // Record ONLY non-secret metadata (host and requested scope); never store or log `link.url`.
      if (link.auth_host) {
        this.authHost = link.auth_host;
      }
      if (link.requested_scope) {
        this.requestedScope = link.requested_scope;
      }
      // Per the HTML spec, `window.open(..., 'noopener,noreferrer')` always returns
      // `null` even when the tab opens, so do not infer popup blocking from its return value.
      openInNewTab(link.url, 'noopener,noreferrer');
      this.authorizationOpened = true;
      // Continue polling so completion of native login transitions to `authorized`.
      if (this.attempt && isActivePollingState(this.attempt.state)) {
        this.schedulePoll();
      }
    } catch (err) {
      if (!this.destroyed) {
        this.setErrorFromApi(err);
        // Refresh attempt state in case version changed or attempt expired/lost.
        if (this.attempt) {
          void this.pollAttemptOnce();
        }
      }
    } finally {
      if (!this.destroyed) {
        this.actionPending = null;
      }
    }
  }

  private async handleCheckConnection(): Promise<void> {
    if (!this.agentId || !this.attempt || this.actionPending) return;
    this.actionPending = 'check';
    this.inlineError = null;
    try {
      const updated = await checkMcpAuthAttempt(
        this.agentId,
        this.attempt.id,
        this.attempt.version
      );
      if (this.destroyed) return;
      this.applyAttemptUpdate(updated);
    } catch (err) {
      if (!this.destroyed) {
        this.setErrorFromApi(err);
        if (this.attempt) {
          void this.pollAttemptOnce();
        }
      }
    } finally {
      if (!this.destroyed) {
        this.actionPending = null;
      }
    }
  }

  private async handleCancel(): Promise<void> {
    if (!this.agentId || !this.attempt || this.actionPending) return;
    this.stopPolling();
    this.actionPending = 'cancel';
    this.inlineError = null;
    this.restoredFromReload = false;
    try {
      const updated = await cancelMcpAuthAttempt(
        this.agentId,
        this.attempt.id,
        this.attempt.version
      );
      if (this.destroyed) return;
      this.applyAttemptUpdate(updated);
    } catch (err) {
      if (!this.destroyed) {
        this.setErrorFromApi(err);
        if (this.attempt) {
          void this.pollAttemptOnce();
        }
      }
    } finally {
      if (!this.destroyed) {
        this.actionPending = null;
      }
    }
  }

  /**
   * Explicitly cancels the current non-terminal attempt using CAS `version`,
   * preserving attempt history, and starts a fresh login attempt only after
   * cancellation is confirmed. Never silently starts a second login or deletes
   * prior attempts (p1-functional-assessment.md #1).
   */
  private async handleCancelAndRetry(): Promise<void> {
    if (!this.agentId || !this.attempt || this.actionPending) return;
    this.stopPolling();
    this.clearFreshnessTimer();
    this.actionPending = 'cancel-retry';
    this.inlineError = null;
    this.restoredFromReload = false;
    try {
      const cancelled = await cancelMcpAuthAttempt(
        this.agentId,
        this.attempt.id,
        this.attempt.version
      );
      if (this.destroyed) return;
      this.applyAttemptUpdate(cancelled);
      // If a previously committed `ready` won over cancellation, keep `ready` and do not start a new login.
      if (cancelled.state === 'ready') {
        return;
      }
      this.authHost = null;
      this.requestedScope = null;
      this.authorizationOpened = false;
      const serverName = this.attempt?.server_name || this.selectedServerName;
      if (!serverName) return;
      const created = await createMcpAuthAttempt(this.agentId, {
        serverName,
        requestId: generateRequestId(),
        mode: 'login',
      });
      if (this.destroyed) return;
      this.applyAttemptUpdate(created);
    } catch (err) {
      if (!this.destroyed) {
        this.setErrorFromApi(err);
        if (this.attempt) {
          void this.pollAttemptOnce();
        }
      }
    } finally {
      if (!this.destroyed) {
        this.actionPending = null;
      }
    }
  }

  /**
   * Explicit user-triggered continuation after `ready` (design.md §2).
   * Seeds a non-secret suggested continuation draft in the chat composer and
   * navigates back to chat without ever sending a message automatically.
   */
  private handleContinueInChat(): void {
    const serverName = this.attempt?.server_name || this.selectedServerName;
    const draft = buildMcpAuthContinuationDraft(serverName);
    const currentUserId = this.resolveCurrentUserId();
    const conversationKey =
      this.returnContext.conversationKey || buildAgentDMKey(this.agentId, currentUserId);

    if (conversationKey) {
      let alreadySeeded = false;
      try {
        const existing = localStorage.getItem(chatDraftStorageKey(conversationKey));
        alreadySeeded = Boolean(existing?.trimEnd().endsWith(draft));
      } catch {
        // Ignore storage errors in private browsing mode.
      }
      if (!alreadySeeded) {
        seedChatDraft(conversationKey, draft);
      }
    }

    const chatReturnTo = this.returnContext.returnTo?.startsWith('/chat/')
      ? this.returnContext.returnTo
      : null;
    const targetPath =
      chatReturnTo ||
      (conversationKey ? chatConversationPath({ conversationKey }) : null) ||
      `/agents/${encodeURIComponent(this.agentId)}`;
    navigateTo(targetPath);
  }

  private async handleCopyTunnelCommand(): Promise<void> {
    const cmd = this.validatedTunnelCommand;
    if (!cmd) return;
    try {
      await navigator.clipboard.writeText(cmd);
      this.copiedTunnelCmd = true;
      if (this.copyResetTimer !== null) {
        clearTimeout(this.copyResetTimer);
      }
      this.copyResetTimer = setTimeout(() => {
        this.copiedTunnelCmd = false;
        this.copyResetTimer = null;
      }, 2000);
    } catch {
      // Clipboard API unavailable in some non-secure contexts.
    }
  }

  private stepIndex(state: McpAuthAttemptState | null): number {
    if (!state) return 0;
    switch (state) {
      case 'starting':
      case 'awaiting_authorization':
        return 1;
      case 'authorized':
        return 2;
      case 'checking':
      case 'verification_failed':
        return 3;
      case 'ready':
        return 4;
      case 'cancelled':
      case 'expired':
      case 'failed':
        return 0;
    }
  }

  private renderSteps(): TemplateResult {
    const activeIdx = this.stepIndex(this.attempt?.state ?? null);
    const readyFresh = this.attempt ? isAttemptReadyFresh(this.attempt) : false;
    const labels = [
      '1. Review & tunnel',
      '2. Sign in',
      '3. Account connected',
      '4. Check connection',
      '5. Ready',
    ];
    return html`
      <div class="steps" data-testid="mcp-auth-steps">
        ${labels.map((label, idx) => {
          const isDone = idx < activeIdx || (idx === 4 && readyFresh);
          const isActive = idx === activeIdx && !(idx === 4 && readyFresh);
          const cls = isDone ? 'step done' : isActive ? 'step active' : 'step';
          return html`<span class=${cls}>${label}</span>`;
        })}
      </div>
    `;
  }

  private renderAttemptBadge(attempt: McpAuthAttempt): TemplateResult {
    switch (attempt.state) {
      case 'ready':
        return isAttemptReadyFresh(attempt)
          ? html`<sl-badge variant="success" pill>Ready</sl-badge>`
          : html`<sl-badge variant="neutral" pill>Previously verified</sl-badge>`;
      case 'awaiting_authorization':
        return html`<sl-badge variant="primary" pill>Awaiting authorization</sl-badge>`;
      case 'starting':
      case 'checking':
        return html`<sl-badge variant="primary" pill>In progress</sl-badge>`;
      case 'authorized':
        return html`<sl-badge variant="primary" pill>Account connected</sl-badge>`;
      case 'verification_failed':
        return html`<sl-badge variant="warning" pill>Not verified</sl-badge>`;
      case 'expired':
        return html`<sl-badge variant="warning" pill>Expired</sl-badge>`;
      case 'cancelled':
        return html`<sl-badge variant="neutral" pill>Cancelled</sl-badge>`;
      case 'failed':
        return html`<sl-badge variant="danger" pill>Failed</sl-badge>`;
    }
  }

  private renderServerSelector(): TemplateResult | typeof nothing {
    if (this.loadingServers) {
      return html`
        <div class="card" data-testid="mcp-auth-servers-loading">
          <div class="progress-row">
            <sl-spinner></sl-spinner>
            <p class="muted">Loading configured MCP servers…</p>
          </div>
        </div>
      `;
    }

    if (this.servers.length === 0) {
      if (this.serversLoadError) {
        return nothing;
      }
      return html`
        <div class="card" data-testid="mcp-auth-empty-servers">
          <h3>Configured MCP servers</h3>
          <div class="callout">
            <div class="callout-header">
              <sl-icon name="shield-lock"></sl-icon>
              <span>No MCP servers configured on this agent</span>
            </div>
            <p>
              Add a <code>streamable-http</code> MCP server in the agent template's
              <code>scion-agent.yaml</code> or inline <code>mcp_servers</code> configuration
              (without a static <code>Authorization</code> header) to sign in here.
            </p>
          </div>
        </div>
      `;
    }

    const hasEligible = this.servers.some((s) => s.eligible);

    return html`
      <div class="card" data-testid="mcp-auth-server-selector">
        <h3>Configured MCP servers</h3>
        <div class="server-list">
          ${this.servers.map((srv) => {
            if (!srv.eligible) {
              return html`
                <div
                  class="server-row ineligible"
                  data-testid="mcp-auth-server-ineligible-${srv.name}"
                >
                  <div class="server-row-top">
                    <div class="server-row-title">
                      <span class="server-name">${srv.name}</span>
                      <sl-badge variant="neutral" pill>${srv.source}</sl-badge>
                      <sl-badge variant="warning" pill>Not eligible</sl-badge>
                    </div>
                  </div>
                  ${srv.url ? html`<div class="server-url">${srv.url}</div>` : nothing}
                  <div class="server-ineligible-reason">
                    ${describeMcpAuthIneligibleReason(srv.ineligible_reason)}
                  </div>
                </div>
              `;
            }

            const isSelected = srv.name === this.selectedServerName;
            const liveAttempt =
              isSelected && this.attempt && this.attempt.server_name === srv.name
                ? this.attempt
                : srv.latest_attempt;
            return html`
              <button
                type="button"
                class="server-row ${isSelected ? 'selected' : ''}"
                aria-pressed=${isSelected ? 'true' : 'false'}
                ?disabled=${this.actionPending !== null}
                data-testid="mcp-auth-server-option-${srv.name}"
                @click=${(): void => {
                  this.handleSelectServer(srv.name);
                }}
              >
                <div class="server-row-top">
                  <div class="server-row-title">
                    <span class="server-name">${srv.name}</span>
                    <sl-badge variant="neutral" pill>${srv.source}</sl-badge>
                  </div>
                  ${liveAttempt ? this.renderAttemptBadge(liveAttempt) : nothing}
                </div>
                ${srv.url ? html`<div class="server-url">${srv.url}</div>` : nothing}
              </button>
            `;
          })}
        </div>
        ${!hasEligible
          ? html`
              <div class="callout callout-warning" data-testid="mcp-auth-no-eligible-servers">
                <div class="callout-header">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>No eligible OAuth MCP servers</span>
                </div>
                <p>
                  None of the configured MCP servers on this agent support native OAuth sign-in.
                  Configure a global-scope <code>streamable-http</code> server with an
                  <code>https://</code> URL and no static <code>Authorization</code> header.
                </p>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderReviewSummary(): TemplateResult {
    const serverName = this.effectiveServerName;
    const configuredUrl = this.selectedServer?.url?.trim() || null;

    return html`
      <div class="kv-list" data-testid="mcp-auth-review-summary">
        <div class="kv-row">
          <span class="kv-key">Configured MCP server</span>
          <span class="kv-val" data-testid="mcp-auth-server-name">
            ${serverName ? serverName : html`<span class="kv-unknown">None selected</span>`}
          </span>
        </div>
        <div class="kv-row">
          <span class="kv-key">Configured server URL</span>
          <span class="kv-val" data-testid="mcp-auth-server-url">
            ${configuredUrl ? configuredUrl : html`<span class="kv-unknown">Unknown</span>`}
          </span>
        </div>
        <div class="kv-row">
          <span class="kv-key">Requesting agent</span>
          <span class="kv-val" data-testid="mcp-auth-agent-label">${this.displayAgentLabel}</span>
        </div>
        <div class="kv-row">
          <span class="kv-key">Authorization destination</span>
          <span class="kv-val" data-testid="mcp-auth-destination">
            ${this.authHost ? this.authHost : html`<span class="kv-unknown">Unknown</span>`}
          </span>
        </div>
        <div class="kv-row">
          <span class="kv-key">Requested scope</span>
          <span class="kv-val" data-testid="mcp-auth-scope">
            ${this.requestedScope
              ? this.requestedScope
              : html`<span class="kv-unknown">Unknown</span>`}
          </span>
        </div>
      </div>
    `;
  }

  private renderTunnelPrerequisite(): TemplateResult {
    const cmd = this.validatedTunnelCommand;
    const port = this.effectiveCallbackPort;

    if (port <= 0) {
      return html`
        <div class="callout" data-testid="mcp-auth-tunnel-prereq" data-mode="dynamic">
          <div class="callout-header">
            <sl-icon name="terminal"></sl-icon>
            <span>Local tunnel required during sign-in</span>
          </div>
          <p>
            This native-login route requires a local Scion CLI on the machine running this browser.
            Click <strong>Connect</strong> to start native sign-in — the exact
            <code>scion tunnel</code> command for Claude Code's callback port will appear before you
            open the authorization link.
          </p>
        </div>
      `;
    }

    return html`
      <div class="callout callout-warning" data-testid="mcp-auth-tunnel-prereq" data-mode="port">
        <div class="callout-header">
          <sl-icon name="terminal"></sl-icon>
          <span>Local tunnel required before signing in</span>
        </div>
        <p>
          This native-login compatibility route requires a local Scion CLI on the machine running
          this browser. Start the loopback tunnel so <code>localhost:${port}</code> on this
          browser's machine reaches the agent's callback listener before clicking
          <strong>Open authorization</strong>:
        </p>
        ${cmd
          ? html`
              <div class="command-box" data-testid="mcp-auth-tunnel-command">
                <code>${cmd}</code>
                <sl-button
                  size="small"
                  variant="default"
                  data-testid="mcp-auth-copy-tunnel-btn"
                  @click=${(): void => {
                    void this.handleCopyTunnelCommand();
                  }}
                >
                  <sl-icon
                    slot="prefix"
                    name=${this.copiedTunnelCmd ? 'clipboard-check' : 'clipboard'}
                  ></sl-icon>
                  ${this.copiedTunnelCmd ? 'Copied' : 'Copy'}
                </sl-button>
              </div>
            `
          : html`
              <p class="muted" data-testid="mcp-auth-tunnel-unavailable">
                Tunnel command unavailable: agent slug or callback port could not be validated.
              </p>
            `}
        <p class="muted">
          Warning: <code>localhost</code> must resolve to and reach this tunnel on the same machine
          running your browser, or the OAuth redirect callback will fail.
        </p>
      </div>
    `;
  }

  private renderUnsupportedNotice(): TemplateResult | typeof nothing {
    const reason = this.unsupportedReason;
    if (!reason) return nothing;
    return html`
      <div
        class="callout callout-warning"
        role="status"
        data-testid="mcp-auth-unsupported"
        data-reason=${reason.code}
      >
        <div class="callout-header">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <span>${reason.title}</span>
          <span class="error-code">${reason.code}</span>
        </div>
        <p>${reason.detail}</p>
      </div>
    `;
  }

  private renderRestoredNotice(): TemplateResult | typeof nothing {
    if (!this.restoredFromReload || !this.attempt) return nothing;
    const active = !isTerminalMcpAuthState(this.attempt.state);
    return html`
      <div class="callout" role="status" data-testid="mcp-auth-restored-notice">
        <div class="callout-header">
          <sl-icon name="arrow-clockwise"></sl-icon>
          <span>${active ? 'Restored active attempt' : 'Restored latest attempt'}</span>
        </div>
        <p>
          ${active
            ? 'Your current creator-owned authorization attempt was restored after reload. Continue below, or use Cancel / Cancel & retry to end it cleanly before starting a new sign-in.'
            : 'Your last recorded verification attempt was restored after reload.'}
        </p>
      </div>
    `;
  }

  private renderCancelRetryButton(): TemplateResult {
    return html`
      <sl-button
        variant="default"
        ?loading=${this.actionPending === 'cancel-retry'}
        ?disabled=${this.actionPending !== null || this.unsupportedReason !== null}
        data-testid="mcp-auth-cancel-retry-btn"
        @click=${(): void => {
          void this.handleCancelAndRetry();
        }}
      >
        <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
        Cancel &amp; retry
      </sl-button>
    `;
  }

  private renderInlineError(): TemplateResult | typeof nothing {
    if (!this.inlineError) return nothing;
    return html`
      <div class="callout callout-danger" role="alert" data-testid="mcp-auth-inline-error">
        <div class="callout-header">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <span>${this.inlineError.title}</span>
          ${this.inlineError.code
            ? html`<span class="error-code">${this.inlineError.code}</span>`
            : nothing}
        </div>
        <p>${this.inlineError.detail}</p>
      </div>
    `;
  }

  private renderStateBody(): TemplateResult {
    // Reference freshnessTick so Lit re-renders when the ready freshness timer fires.
    void this.freshnessTick;

    if (this.restoringAttempt) {
      return html`
        <div class="progress-row" data-testid="mcp-auth-restoring">
          <sl-spinner></sl-spinner>
          <p class="muted">Restoring your current authorization attempt…</p>
        </div>
      `;
    }

    const attempt = this.attempt;
    const blockedBySupport = this.unsupportedReason !== null;

    if (!attempt) {
      if (this.restoreError) {
        return html`
          <div class="status-row" data-testid="mcp-auth-state-restore-error">
            <sl-badge variant="danger" pill>Status unavailable</sl-badge>
          </div>
          <p>
            Could not check whether an active authorization attempt already exists. Retry loading
            status before starting a new connection.
          </p>
          <div class="actions">
            <sl-button
              variant="primary"
              ?disabled=${this.restoringAttempt || this.actionPending !== null}
              data-testid="mcp-auth-retry-restore-btn"
              @click=${(): void => {
                void this.restoreSavedAttempt();
              }}
            >
              <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
              Retry status check
            </sl-button>
          </div>
        `;
      }
      return html`
        <div class="status-row">
          <sl-badge variant="neutral" pill>Not started</sl-badge>
        </div>
        <p>
          Review the server details and start the local tunnel above before connecting your account.
          Sign-in runs in a private process outside the agent's conversation transcript.
        </p>
        <div class="actions">
          <sl-button
            variant="primary"
            ?loading=${this.actionPending === 'connect'}
            ?disabled=${this.actionPending !== null || blockedBySupport}
            data-testid="mcp-auth-connect-btn"
            @click=${(): void => {
              void this.handleStartAttempt('login');
            }}
          >
            <sl-icon slot="prefix" name="shield-lock"></sl-icon>
            Connect
          </sl-button>
          <sl-button
            variant="default"
            ?loading=${this.actionPending === 'recheck'}
            ?disabled=${this.actionPending !== null || blockedBySupport}
            data-testid="mcp-auth-initial-check-btn"
            @click=${(): void => {
              void this.handleStartAttempt('check');
            }}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Check existing connection
          </sl-button>
        </div>
      `;
    }

    switch (attempt.state) {
      case 'starting':
        return html`
          <div class="progress-row" data-testid="mcp-auth-state-starting">
            <sl-spinner></sl-spinner>
            <div>
              <h3>Starting native sign-in…</h3>
              <p class="muted">
                Launching a private native login process on the agent container. Polling status
                automatically.
              </p>
            </div>
          </div>
          <div class="actions">
            <sl-button
              variant="default"
              ?loading=${this.actionPending === 'cancel'}
              ?disabled=${this.actionPending !== null}
              data-testid="mcp-auth-cancel-btn"
              @click=${(): void => {
                void this.handleCancel();
              }}
            >
              Cancel
            </sl-button>
            ${this.renderCancelRetryButton()}
          </div>
        `;

      case 'awaiting_authorization':
        return html`
          <div class="status-row" data-testid="mcp-auth-state-awaiting">
            <sl-badge variant="primary" pill>Awaiting authorization</sl-badge>
            <span class="muted">Expires ${formatInstantWithZone(attempt.expires_at)}</span>
          </div>
          <p>
            Open the authorization page in a new browser tab to sign in and consent. When the
            provider redirects back to <code>localhost:${attempt.callback_port}</code> through your
            tunnel, this page will update automatically.
          </p>
          ${this.authorizationOpened
            ? html`
                <div class="progress-row" data-testid="mcp-auth-waiting-callback">
                  <sl-spinner></sl-spinner>
                  <p class="muted">
                    Waiting for sign-in to complete in your browser and return through the local
                    tunnel… If the new tab did not open, allow pop-ups for this site and choose
                    <strong>Open link again</strong>.
                  </p>
                </div>
              `
            : nothing}
          <div class="actions">
            <sl-button
              variant="primary"
              ?loading=${this.actionPending === 'open-link'}
              ?disabled=${this.actionPending !== null}
              data-testid="mcp-auth-open-link-btn"
              @click=${(): void => {
                void this.handleOpenAuthorization();
              }}
            >
              <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
              ${this.authorizationOpened ? 'Open link again' : 'Open authorization'}
            </sl-button>
            <sl-button
              variant="default"
              ?loading=${this.actionPending === 'cancel'}
              ?disabled=${this.actionPending !== null}
              data-testid="mcp-auth-cancel-btn"
              @click=${(): void => {
                void this.handleCancel();
              }}
            >
              Cancel
            </sl-button>
            ${this.renderCancelRetryButton()}
          </div>
        `;

      case 'authorized':
        return html`
          <div class="status-row" data-testid="mcp-auth-state-authorized">
            <sl-badge variant="primary" pill>Account connected</sl-badge>
          </div>
          <div class="callout" data-testid="mcp-auth-authorized-notice">
            <div class="callout-header">
              <sl-icon name="shield-lock"></sl-icon>
              <span>Account connected; check connection to verify access.</span>
            </div>
            <p>
              Sign-in finished, but authenticated MCP access has not been verified yet. Run a
              connection check before treating this server as ready.
            </p>
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              ?loading=${this.actionPending === 'check'}
              ?disabled=${this.actionPending !== null || !attempt.can_check}
              data-testid="mcp-auth-check-btn"
              @click=${(): void => {
                void this.handleCheckConnection();
              }}
            >
              <sl-icon slot="prefix" name="check-circle"></sl-icon>
              Check connection
            </sl-button>
            <sl-button
              variant="default"
              ?loading=${this.actionPending === 'cancel'}
              ?disabled=${this.actionPending !== null}
              data-testid="mcp-auth-cancel-btn"
              @click=${(): void => {
                void this.handleCancel();
              }}
            >
              Cancel
            </sl-button>
            ${this.renderCancelRetryButton()}
          </div>
        `;

      case 'checking':
        return html`
          <div class="progress-row" data-testid="mcp-auth-state-checking">
            <sl-spinner></sl-spinner>
            <div>
              <h3>Checking connection…</h3>
              <p class="muted">
                Running an authenticated native MCP health check against
                <code>${attempt.server_name}</code>.
              </p>
            </div>
          </div>
          <div class="actions">
            <sl-button
              variant="default"
              ?loading=${this.actionPending === 'cancel'}
              ?disabled=${this.actionPending !== null}
              data-testid="mcp-auth-cancel-btn"
              @click=${(): void => {
                void this.handleCancel();
              }}
            >
              Cancel
            </sl-button>
          </div>
        `;

      case 'verification_failed': {
        const desc = describeMcpAuthError(
          attempt.error_code ?? 'verification_failed',
          this.effectiveServerName
        );
        return html`
          <div class="status-row" data-testid="mcp-auth-state-verification-failed">
            <sl-badge variant="warning" pill>Account connected · Not verified</sl-badge>
            <span class="error-code">${attempt.error_code ?? 'verification_failed'}</span>
          </div>
          <div class="callout callout-danger">
            <div class="callout-header">
              <sl-icon name="exclamation-triangle"></sl-icon>
              <span>${desc.title}</span>
            </div>
            <p>${desc.detail}</p>
          </div>
          <div class="actions">
            ${attempt.can_check
              ? html`
                  <sl-button
                    variant="primary"
                    ?loading=${this.actionPending === 'check'}
                    ?disabled=${this.actionPending !== null}
                    data-testid="mcp-auth-retry-check-btn"
                    @click=${(): void => {
                      void this.handleCheckConnection();
                    }}
                  >
                    <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                    Check connection
                  </sl-button>
                `
              : nothing}
            <sl-button
              variant="default"
              ?loading=${this.actionPending === 'recheck'}
              ?disabled=${this.actionPending !== null}
              data-testid="mcp-auth-fresh-check-btn"
              @click=${(): void => {
                void this.handleStartAttempt('check');
              }}
            >
              Start fresh check
            </sl-button>
            <sl-button
              variant="default"
              ?loading=${this.actionPending === 'cancel'}
              ?disabled=${this.actionPending !== null}
              data-testid="mcp-auth-cancel-btn"
              @click=${(): void => {
                void this.handleCancel();
              }}
            >
              Cancel
            </sl-button>
            ${this.renderCancelRetryButton()}
          </div>
        `;
      }

      case 'ready': {
        const fresh = isAttemptReadyFresh(attempt);
        if (fresh) {
          const continuationDraft = buildMcpAuthContinuationDraft(attempt.server_name);
          return html`
            <div class="status-row" data-testid="mcp-auth-state-ready">
              <sl-badge variant="success" pill>Ready</sl-badge>
            </div>
            <div class="callout callout-success">
              <div class="callout-header">
                <sl-icon name="check-circle"></sl-icon>
                <span>${attempt.server_name} is verified and ready</span>
              </div>
              <p>
                Authenticated MCP access succeeded for this agent container. If an already-running
                conversational session does not recognize the new connection, restart the agent
                explicitly and run a fresh check.
              </p>
            </div>
            <div class="kv-list" data-testid="mcp-auth-ready-meta">
              <div class="kv-row">
                <span class="kv-key">Verified at</span>
                <span class="kv-val" data-testid="mcp-auth-verified-at">
                  ${attempt.verified_at
                    ? formatInstantWithZone(attempt.verified_at)
                    : html`<span class="kv-unknown">Unknown</span>`}
                </span>
              </div>
              <div class="kv-row">
                <span class="kv-key">Verification fresh until</span>
                <span class="kv-val" data-testid="mcp-auth-expires-at">
                  ${formatInstantWithZone(attempt.expires_at)}
                </span>
              </div>
            </div>
            <div class="callout" data-testid="mcp-auth-continuation-box">
              <div class="callout-header">
                <sl-icon name="chat-dots"></sl-icon>
                <span>Continue your task manually</span>
              </div>
              <p class="muted">
                Task continuation is never automatic. Choosing <strong>Continue in chat</strong>
                returns to chat with this non-secret suggestion placed in the composer for you to
                review and send:
              </p>
              <div class="continuation-draft" data-testid="mcp-auth-continuation-draft">
                ${continuationDraft}
              </div>
            </div>
            <div class="actions">
              <sl-button
                variant="primary"
                data-testid="mcp-auth-continue-chat-btn"
                @click=${(): void => {
                  this.handleContinueInChat();
                }}
              >
                <sl-icon slot="prefix" name="chat-dots"></sl-icon>
                Continue in chat
              </sl-button>
              <sl-button
                variant="default"
                data-testid="mcp-auth-return-agent-btn"
                @click=${(): void => {
                  navigateTo(`/agents/${encodeURIComponent(this.agentId)}`);
                }}
              >
                Return to agent
              </sl-button>
              <sl-button
                variant="default"
                ?loading=${this.actionPending === 'recheck'}
                ?disabled=${this.actionPending !== null}
                data-testid="mcp-auth-recheck-btn"
                @click=${(): void => {
                  void this.handleStartAttempt('check');
                }}
              >
                <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                Re-check connection
              </sl-button>
            </div>
          `;
        }
        return html`
          <div class="status-row" data-testid="mcp-auth-state-stale-ready">
            <sl-badge variant="neutral" pill>Previously verified</sl-badge>
          </div>
          <div class="callout callout-warning">
            <div class="callout-header">
              <sl-icon name="exclamation-triangle"></sl-icon>
              <span>Previously verified; check again</span>
            </div>
            <p>
              The verification window for this attempt has elapsed. Run a fresh connection check to
              confirm current authenticated access.
            </p>
          </div>
          <div class="kv-list">
            <div class="kv-row">
              <span class="kv-key">Last verified at</span>
              <span class="kv-val">
                ${attempt.verified_at
                  ? formatInstantWithZone(attempt.verified_at)
                  : html`<span class="kv-unknown">Unknown</span>`}
              </span>
            </div>
            <div class="kv-row">
              <span class="kv-key">Window ended</span>
              <span class="kv-val">${formatInstantWithZone(attempt.expires_at)}</span>
            </div>
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              ?loading=${this.actionPending === 'recheck'}
              ?disabled=${this.actionPending !== null || blockedBySupport}
              data-testid="mcp-auth-check-again-btn"
              @click=${(): void => {
                void this.handleStartAttempt('check');
              }}
            >
              <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
              Check connection again
            </sl-button>
            <sl-button
              variant="default"
              ?loading=${this.actionPending === 'connect'}
              ?disabled=${this.actionPending !== null || blockedBySupport}
              data-testid="mcp-auth-reconnect-btn"
              @click=${(): void => {
                void this.handleStartAttempt('login');
              }}
            >
              Connect again
            </sl-button>
          </div>
        `;
      }

      case 'cancelled':
      case 'expired':
      case 'failed': {
        const errorCode: McpAuthErrorCode | undefined =
          attempt.error_code ??
          (attempt.state === 'cancelled'
            ? 'cancelled'
            : attempt.state === 'expired'
              ? 'expired'
              : undefined);
        const desc = describeMcpAuthError(errorCode, this.effectiveServerName);
        const badgeVariant =
          attempt.state === 'cancelled'
            ? 'neutral'
            : attempt.state === 'expired'
              ? 'warning'
              : 'danger';
        const badgeLabel =
          attempt.state === 'cancelled'
            ? 'Cancelled'
            : attempt.state === 'expired'
              ? 'Expired'
              : 'Failed';
        return html`
          <div class="status-row" data-testid="mcp-auth-state-terminal">
            <sl-badge variant=${badgeVariant} pill>${badgeLabel}</sl-badge>
            ${errorCode
              ? html`<span class="error-code" data-testid="mcp-auth-error-code">${errorCode}</span>`
              : nothing}
          </div>
          <div class="callout ${attempt.state === 'cancelled' ? '' : 'callout-danger'}">
            <div class="callout-header">
              <sl-icon
                name=${attempt.state === 'cancelled' ? 'x-circle' : 'exclamation-triangle'}
              ></sl-icon>
              <span>${desc.title}</span>
            </div>
            <p>${desc.detail}</p>
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              ?loading=${this.actionPending === 'connect'}
              ?disabled=${this.actionPending !== null || blockedBySupport}
              data-testid="mcp-auth-connect-btn"
              @click=${(): void => {
                void this.handleStartAttempt('login');
              }}
            >
              <sl-icon slot="prefix" name="shield-lock"></sl-icon>
              Retry connection
            </sl-button>
            <sl-button
              variant="default"
              ?loading=${this.actionPending === 'recheck'}
              ?disabled=${this.actionPending !== null || blockedBySupport}
              data-testid="mcp-auth-recheck-btn"
              @click=${(): void => {
                void this.handleStartAttempt('check');
              }}
            >
              <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
              Check connection
            </sl-button>
          </div>
        `;
      }
    }
  }

  override render(): TemplateResult {
    if (!this.featureEnabled) {
      return html`<scion-page-404></scion-page-404>`;
    }

    const unsupported = this.unsupportedReason;
    const hideTunnelForUnsupported =
      unsupported?.code === 'non_creator' ||
      unsupported?.code === 'no_attach_permission' ||
      unsupported?.code === 'unsupported_client' ||
      unsupported?.code === 'unsupported_runtime';

    const hideServersForUnsupported =
      unsupported?.code === 'non_creator' || unsupported?.code === 'no_attach_permission';

    const showConnectionCard =
      this.selectedServerName !== null ||
      this.attempt !== null ||
      unsupported !== null ||
      this.serversLoadError;

    const showTunnelPrereq =
      !hideTunnelForUnsupported &&
      this.selectedServerName !== null &&
      (!this.attempt ||
        this.attempt.state === 'starting' ||
        this.attempt.state === 'awaiting_authorization' ||
        isTerminalMcpAuthState(this.attempt.state));

    const backHref = this.returnContext.returnTo || `/agents/${encodeURIComponent(this.agentId)}`;
    const backLabel = this.returnContext.returnTo?.startsWith('/chat/')
      ? 'Back to chat'
      : 'Back to agent';

    const headingText = this.effectiveServerName
      ? `Authorize ${this.effectiveServerName}`
      : 'MCP Client Authorization';

    return html`
      <div class="page" data-testid="mcp-auth-review-page">
        <div class="top-bar">
          <div>
            <div class="eyebrow">Private MCP Client Authorization</div>
            <h2>${headingText}</h2>
          </div>
          ${this.agentId
            ? html`
                <sl-button
                  size="small"
                  variant="default"
                  data-testid="mcp-auth-back-btn"
                  @click=${(): void => {
                    navigateTo(backHref);
                  }}
                >
                  <sl-icon slot="prefix" name="arrow-left"></sl-icon>
                  ${backLabel}
                </sl-button>
              `
            : nothing}
        </div>

        ${this.loadingAgent
          ? html`
              <div class="card">
                <div class="loading-box" data-testid="mcp-auth-loading">
                  <sl-spinner></sl-spinner>
                  <span>Loading agent details…</span>
                </div>
              </div>
            `
          : this.agentLoadError
            ? html`
                <div class="card">
                  <div
                    class="callout callout-danger"
                    role="alert"
                    data-testid="mcp-auth-agent-error"
                  >
                    <div class="callout-header">
                      <sl-icon name="exclamation-triangle"></sl-icon>
                      <span>Unable to open MCP authorization</span>
                    </div>
                    <p>${this.agentLoadError}</p>
                  </div>
                </div>
              `
            : html`
                ${this.renderSteps()}
                ${!hideServersForUnsupported ? this.renderServerSelector() : nothing}
                ${showConnectionCard
                  ? html`
                      <div class="card">
                        <h3>Connection summary</h3>
                        ${this.renderReviewSummary()} ${this.renderUnsupportedNotice()}
                        ${showTunnelPrereq ? this.renderTunnelPrerequisite() : nothing}
                        ${this.renderRestoredNotice()} ${this.renderInlineError()}
                        ${this.selectedServerName !== null || this.attempt !== null
                          ? this.renderStateBody()
                          : nothing}
                      </div>
                    `
                  : nothing}
              `}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-agent-mcp-auth': ScionPageAgentMcpAuth;
  }
}
