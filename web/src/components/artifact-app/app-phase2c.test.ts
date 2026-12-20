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

import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import {
  ARTIFACTS_APPS_FLAG,
  ARTIFACTS_HTML_REVIEWS_FLAG,
  isFeatureEnabled,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import { APP_BOOTSTRAP_TYPE, APP_BRIDGE_PROTOCOL, ArtifactAppBridge } from './app-bridge.js';
import { ArtifactAppController, type ArtifactAppStateSnapshot } from './app-controller.js';
import './app-confirm-dialog.js';
import './app-panel.js';
import '../artifact-review/html-review-panel.js';
import { HTML_REVIEW_PROTOCOL, HTMLReviewBridge } from '../artifact-review/html-review-bridge.js';
import type { ScionAppConfirmDialog } from './app-confirm-dialog.js';
import type { ScionAppPanel } from './app-panel.js';
import type { ScionHtmlReviewPanel } from '../artifact-review/html-review-panel.js';

const EXPLAIN_ACTION = {
  name: 'explainVariance',
  label: 'Explain variance',
  mode: 'typed',
  input: {
    quarter: { kind: 'enum' as const, enum: ['Q1', 'Q2', 'Q3', 'Q4'] },
  },
  output: {
    explanation: { kind: 'string' as const, type: 'string', maxLength: 2000 },
  },
};

function reqUrl(input: RequestInfo | URL): string {
  if (typeof input === 'string') return input;
  if (input instanceof URL) return input.toString();
  return input.url;
}

function makeJsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeMockIframe() {
  const postMessage = vi.fn();
  const iframe = {
    contentWindow: { postMessage },
  } as unknown as HTMLIFrameElement;
  return {
    iframe,
    postMessage,
    getPort: (index?: number) => {
      const idx = index ?? postMessage.mock.calls.length - 1;
      const call = postMessage.mock.calls[idx];
      return (call?.[2] as Transferable[])?.[0] as MessagePort;
    },
    getBoot: (index?: number) => {
      const idx = index ?? postMessage.mock.calls.length - 1;
      const call = postMessage.mock.calls[idx];
      return call?.[0] as {
        type: string;
        mountId: string;
        generation: number;
        channels?: string[];
        theme?: string;
      };
    },
  };
}

function flush(ms = 25): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
}

describe('Phase 2C: Authoring Kit, Accessibility, Old-Helper & Review Integration', () => {
  const origFetch = globalThis.fetch;

  beforeEach(() => {
    window.__SCION_FEATURES__ = {};
    resetServerFlagStateForTests();
  });

  afterEach(() => {
    globalThis.fetch = origFetch;
    document.body.innerHTML = '';
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('ships complete authoring kit with README and Shift+F10 keyboard review support', () => {
    const fixtureDir = resolve(process.cwd(), '../pkg/artifacts/testdata/interactive-app');
    const readme = readFileSync(resolve(fixtureDir, 'README.md'), 'utf8');
    expect(readme).toContain('scion.app.v1:bootstrap');
    expect(readme).toContain('scion.review.v1');
    expect(readme).toContain('--scion-surface');
    expect(readme).toContain('--app');

    const helper = readFileSync(resolve(fixtureDir, 'scion-app-helper.js'), 'utf8');
    expect(helper).toContain('F10');
    expect(helper).toContain('shiftKey');

    const indexHtml = readFileSync(resolve(fixtureDir, 'index.html'), 'utf8');
    expect(indexHtml).toContain(':focus-visible');
  });

  it('app-confirm-dialog announces owner/action/fields to screen readers and restores focus on sl-after-hide and unmount without premature restore during sl-hide', async () => {
    const triggerBtn = document.createElement('button');
    triggerBtn.textContent = 'Trigger';
    document.body.appendChild(triggerBtn);
    triggerBtn.focus();
    expect(document.activeElement).toBe(triggerBtn);

    const dialog = document.createElement('scion-app-confirm-dialog') as ScionAppConfirmDialog;
    dialog.open = true;
    dialog.returnFocusTo = triggerBtn;
    dialog.proposal = {
      mountId: 'm-1',
      generation: 1,
      correlationId: 'c-1',
      ownerDisplayName: 'Forecast Agent',
      action: EXPLAIN_ACTION,
      normalizedInput: { quarter: 'Q4' },
    };
    document.body.appendChild(dialog);
    await dialog.updateComplete;

    // Screen-reader announcement region summarizes owner, action, and normalized fields
    const srSummary = dialog.shadowRoot?.querySelector('[data-confirm-sr-summary]');
    expect(srSummary?.getAttribute('role')).toBe('status');
    expect(srSummary?.getAttribute('aria-live')).toBe('polite');
    expect(srSummary?.textContent).toContain('Explain variance');
    expect(srSummary?.textContent).toContain('Forecast Agent');
    expect(srSummary?.textContent).toContain('quarter: Q4');

    // Move focus away from triggerBtn (simulating focus held inside sl-dialog's focus trap)
    const otherBtn = document.createElement('button');
    document.body.appendChild(otherBtn);
    otherBtn.focus();
    expect(document.activeElement).toBe(otherBtn);

    const slDialog = dialog.shadowRoot?.querySelector('sl-dialog') as HTMLElement;
    expect(slDialog).not.toBeNull();

    // Clicking Cancel emits app-confirm-cancel but does NOT prematurely steal/mark-restored
    // focus while sl-dialog's focus trap / hide transition is still active.
    const cancelSpy = vi.fn();
    dialog.addEventListener('app-confirm-cancel', cancelSpy);
    const cancelBtn = dialog.shadowRoot?.querySelector('[data-confirm-cancel]') as HTMLElement;
    cancelBtn.click();
    await flush();
    expect(cancelSpy).toHaveBeenCalledTimes(1);
    expect(document.activeElement).toBe(otherBtn);

    // Toggling open=false and firing sl-hide must ALSO not prematurely restore focus
    // or mark focusRestored=true before sl-after-hide fires.
    dialog.open = false;
    await dialog.updateComplete;
    slDialog.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
    await flush();
    expect(document.activeElement).toBe(otherBtn);

    // A bubbled sl-after-hide from a nested child inside sl-dialog must be ignored
    const nested = document.createElement('div');
    slDialog.appendChild(nested);
    nested.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: true, composed: true }));
    await flush();
    expect(document.activeElement).toBe(otherBtn);
    nested.remove();

    // Once sl-after-hide fires on sl-dialog itself, focus is restored reliably to triggerBtn
    slDialog.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: true, composed: true }));
    await flush();
    expect(document.activeElement).toBe(triggerBtn);

    // Reopen and unmount (simulating conditional removal in artifact-detail.ts) -> restores focus
    otherBtn.focus();
    expect(document.activeElement).toBe(otherBtn);
    dialog.open = true;
    await dialog.updateComplete;
    dialog.remove();
    await flush();
    expect(document.activeElement).toBe(triggerBtn);
  });

  it('app-panel provides aria-live="polite" status region, keyboard-accessible aria-expanded history toggle, and manual Retry/Refresh controls', async () => {
    globalThis.fetch = vi.fn(() =>
      Promise.resolve(makeJsonResponse({ requests: [] }))
    ) as unknown as typeof fetch;

    const panel = document.createElement('scion-app-panel') as ScionAppPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 2;
    panel.isCurrentVersion = true;
    panel.ownerDisplayName = 'Forecast Agent';
    panel.actions = [EXPLAIN_ACTION];
    panel.bindingExpired = true;
    panel.statusError = 'Temporary error checking status.';
    panel.polling = false;
    panel.activeRequest = {
      id: 'req-1',
      seq: 2,
      action: 'explainVariance',
      state: 'sent',
      revision: 2,
      createdAt: new Date().toISOString(),
      deadline: new Date(Date.now() + 60_000).toISOString(),
    };
    document.body.appendChild(panel);
    await panel.updateComplete;

    // Polite live status regions
    const liveStatus = panel.shadowRoot?.querySelector('[data-app-live-status]');
    expect(liveStatus?.getAttribute('role')).toBe('status');
    expect(liveStatus?.getAttribute('aria-live')).toBe('polite');
    const statusRegion = panel.shadowRoot?.querySelector('[data-app-status-region]');
    expect(statusRegion?.getAttribute('aria-live')).toBe('polite');

    // Native button with real aria-expanded state for History toggle
    const histBtn = panel.shadowRoot?.querySelector(
      'button[data-app-history-toggle]'
    ) as HTMLButtonElement | null;
    expect(histBtn).not.toBeNull();
    expect(histBtn!.getAttribute('aria-expanded')).toBe('false');
    expect(histBtn!.getAttribute('aria-controls')).toBe('app-history-section');

    histBtn!.click();
    await flush();
    await panel.updateComplete;
    expect(histBtn!.getAttribute('aria-expanded')).toBe('true');

    // Manual Retry and Refresh session buttons dispatch explicit events
    const retrySpy = vi.fn();
    const refreshSpy = vi.fn();
    panel.addEventListener('app-panel-retry', retrySpy);
    panel.addEventListener('app-panel-refresh-session', refreshSpy);

    const retryBtn = panel.shadowRoot?.querySelector('[data-app-retry-btn]') as HTMLButtonElement;
    expect(retryBtn).not.toBeNull();
    retryBtn.click();
    expect(retrySpy).toHaveBeenCalledTimes(1);

    const refreshBtn = panel.shadowRoot?.querySelector(
      '[data-app-refresh-session]'
    ) as HTMLButtonElement;
    expect(refreshBtn).not.toBeNull();
    refreshBtn.click();
    expect(refreshSpy).toHaveBeenCalledTimes(1);
  });

  it('degrades gracefully with non-alarming diagnostic when an old review-only helper never sends scion.app.v1 ready, while standalone HTML review still works', async () => {
    vi.useFakeTimers();
    globalThis.fetch = vi.fn((input: RequestInfo | URL) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Forecast Agent',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: 'binding-old-helper',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    }) as unknown as typeof fetch;

    const mock = makeMockIframe();
    const reviewSelections: string[] = [];
    const reviewBridge = new HTMLReviewBridge({
      onSelection: (sel) => reviewSelections.push(sel.tag),
    });

    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      const prevTimedOut = snap?.bridgeTimedOut ?? false;
      snap = s;
      // Mirrors artifact-detail.ts fallback when old scion-review-helper.js times out
      if (s.bridgeTimedOut && !prevTimedOut) {
        ctrl.setReviewBridge(null, false);
        reviewBridge.attach(mock.iframe, 'light');
      }
    });

    await ctrl.mount(mock.iframe, {
      artifactId: 'art-old-helper',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
      reviewBridge,
      reviewEnabled: true,
      readyTimeoutMs: 5000,
    });

    // Initial bootstrap is scion.app.v1:bootstrap (old scion-review-helper.js ignores it)
    expect(mock.getBoot(0).type).toBe(APP_BOOTSTRAP_TYPE);
    expect(snap!.bridgeTimedOut).toBe(false);

    // Advance 5 seconds -> timeout triggers graceful degradation + standalone review fallback
    vi.advanceTimersByTime(5000);
    expect(snap!.bridgeTimedOut).toBe(true);
    expect(snap!.appEnabled).toBe(false);
    expect(snap!.diagnostic).toBe('helper_timeout');

    // Second bootstrap is standalone scion.review.v1:bootstrap that scion-review-helper.js understands
    expect(mock.postMessage).toHaveBeenCalledTimes(2);
    const reviewBoot = mock.getBoot(1);
    expect(reviewBoot.type).toBe(`${HTML_REVIEW_PROTOCOL}:bootstrap`);

    // Render app-panel and confirm non-alarming diagnostic (no .warning class)
    const panel = document.createElement('scion-app-panel') as ScionAppPanel;
    panel.artifactId = 'art-old-helper';
    panel.viewedSeq = 1;
    panel.bridgeTimedOut = snap!.bridgeTimedOut;
    panel.diagnostic = snap!.diagnostic;
    document.body.appendChild(panel);
    await panel.updateComplete;

    const diag = panel.shadowRoot?.querySelector('[data-app-diagnostic="helper_timeout"]');
    expect(diag).not.toBeNull();
    expect(diag!.classList.contains('warning')).toBe(false);
    const diagText = (diag!.textContent ?? '').replace(/\s+/g, ' ').trim();
    expect(diagText).toContain('scion-app-helper.js');
    expect(diagText).toContain('Ordinary viewing and authorized HTML review remain available');

    // Verify old review helper can now send selection over standalone scion.review.v1 port
    vi.useRealTimers();
    const reviewPort = mock.getPort(1);
    reviewPort.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: reviewBoot.mountId,
      generation: reviewBoot.generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: 'variance-q4',
      excerpt: 'Explain variance',
      rects: [],
    });
    await flush();
    expect(reviewSelections).toEqual(['variance-q4']);

    reviewBridge.destroy();
    ctrl.destroy();
  });

  it('disables app actions with diagnostic when helper responds ready without app channel', async () => {
    globalThis.fetch = vi.fn(() =>
      Promise.resolve(
        makeJsonResponse({
          seq: 1,
          ownerDisplayName: 'Forecast Agent',
          actions: [EXPLAIN_ACTION],
          enabled: true,
          binding: 'b-1',
          expiresAt: new Date(Date.now() + 300_000).toISOString(),
        })
      )
    ) as unknown as typeof fetch;

    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      snap = s;
    });
    const mock = makeMockIframe();
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-no-app',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
      reviewEnabled: true,
    });
    const port = mock.getPort();
    const boot = mock.getBoot();
    port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: boot.mountId,
      generation: boot.generation,
      type: 'ready',
      correlationId: 'r-review-only',
      payload: { channels: ['review'], file: 'index.html' },
    });
    await flush();

    expect(snap!.bridgeReady).toBe(true);
    expect(snap!.appSupported).toBe(false);
    expect(snap!.reviewSupported).toBe(true);
    expect(snap!.appEnabled).toBe(false);
    expect(snap!.diagnostic).toBe('app_channel_unsupported');

    ctrl.destroy();
  });

  it('exercises all 4 flag combinations (apps off/on x review off/on) with strict isolation', async () => {
    // 1. (apps=off, review=off): neither enabled
    setFeatureFlag(ARTIFACTS_APPS_FLAG, false);
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, false);
    expect(isFeatureEnabled(ARTIFACTS_APPS_FLAG)).toBe(false);
    expect(isFeatureEnabled(ARTIFACTS_HTML_REVIEWS_FLAG)).toBe(false);

    // 2. (apps=off, review=on): standalone review works with zero app activity
    setFeatureFlag(ARTIFACTS_APPS_FLAG, false);
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    expect(isFeatureEnabled(ARTIFACTS_APPS_FLAG)).toBe(false);
    expect(isFeatureEnabled(ARTIFACTS_HTML_REVIEWS_FLAG)).toBe(true);
    {
      const mock = makeMockIframe();
      const selections: string[] = [];
      const rb = new HTMLReviewBridge({ onSelection: (s) => selections.push(s.tag) });
      rb.attach(mock.iframe, 'dark');
      const boot = mock.getBoot();
      expect(boot.type).toBe(`${HTML_REVIEW_PROTOCOL}:bootstrap`);
      const port = mock.getPort();
      port.postMessage({
        protocol: HTML_REVIEW_PROTOCOL,
        mountId: boot.mountId,
        generation: boot.generation,
        type: 'selection',
        selectionKind: 'element',
        file: 'index.html',
        tag: 'variance-q4',
        excerpt: 'Explain variance',
        rects: [],
      });
      await flush();
      expect(selections).toEqual(['variance-q4']);
      rb.destroy();
    }

    // 3. (apps=on, review=off): app + theme intact, review channel NOT offered and review messages ignored
    setFeatureFlag(ARTIFACTS_APPS_FLAG, true);
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, false);
    expect(isFeatureEnabled(ARTIFACTS_APPS_FLAG)).toBe(true);
    expect(isFeatureEnabled(ARTIFACTS_HTML_REVIEWS_FLAG)).toBe(false);
    {
      const mock = makeMockIframe();
      const proposals: string[] = [];
      const appBridge = new ArtifactAppBridge({
        onPropose: (p) => proposals.push(p.action),
      });
      const mountId = appBridge.attach(mock.iframe, {
        themeChoice: 'dark',
        offeredChannels: ['app'],
      });
      const boot = mock.getBoot();
      expect(boot.channels).toEqual(['app']);
      expect(boot.theme).toBe('dark');

      const port = mock.getPort();
      const receivedByFrame: Record<string, unknown>[] = [];
      port.onmessage = (e: MessageEvent) => receivedByFrame.push(e.data as Record<string, unknown>);
      port.start();

      port.postMessage({
        protocol: APP_BRIDGE_PROTOCOL,
        mountId,
        generation: 1,
        type: 'ready',
        correlationId: 'r-app-only',
        payload: { channels: ['app'], file: 'index.html' },
      });
      await flush();

      // Theme updates continue to flow over scion.app.v1 with review off
      appBridge.setTheme('light');
      await flush();
      expect(
        receivedByFrame.some(
          (m) =>
            m.protocol === APP_BRIDGE_PROTOCOL &&
            m.type === 'setTheme' &&
            (m.payload as Record<string, unknown>).theme === 'light'
        )
      ).toBe(true);

      // App propose succeeds
      port.postMessage({
        protocol: APP_BRIDGE_PROTOCOL,
        mountId,
        generation: 1,
        type: 'propose',
        correlationId: 'c-app-only',
        payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
      });
      await flush();
      expect(proposals).toEqual(['explainVariance']);
      appBridge.destroy();
    }

    // 4. (apps=on, review=on): both coexist on one negotiated port
    setFeatureFlag(ARTIFACTS_APPS_FLAG, true);
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    expect(isFeatureEnabled(ARTIFACTS_APPS_FLAG)).toBe(true);
    expect(isFeatureEnabled(ARTIFACTS_HTML_REVIEWS_FLAG)).toBe(true);
    {
      const mock = makeMockIframe();
      const proposals: string[] = [];
      const selections: string[] = [];
      const rb = new HTMLReviewBridge({ onSelection: (s) => selections.push(s.tag) });
      const appBridge = new ArtifactAppBridge({
        onPropose: (p) => proposals.push(p.action),
      });
      appBridge.setReviewBridge(rb, true);
      const mountId = appBridge.attach(mock.iframe, {
        themeChoice: 'light',
        offeredChannels: ['app', 'review'],
      });
      const boot = mock.getBoot();
      expect(boot.channels).toEqual(['app', 'review']);

      const port = mock.getPort();
      port.postMessage({
        protocol: APP_BRIDGE_PROTOCOL,
        mountId,
        generation: 1,
        type: 'ready',
        correlationId: 'r-both',
        payload: { channels: ['app', 'review'], file: 'index.html' },
      });
      await flush();

      port.postMessage({
        protocol: HTML_REVIEW_PROTOCOL,
        mountId,
        generation: 1,
        type: 'selection',
        selectionKind: 'element',
        file: 'index.html',
        tag: 'variance-q4',
        excerpt: '',
        rects: [],
      });
      port.postMessage({
        protocol: APP_BRIDGE_PROTOCOL,
        mountId,
        generation: 1,
        type: 'propose',
        correlationId: 'c-both',
        payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
      });
      await flush();

      expect(selections).toEqual(['variance-q4']);
      expect(proposals).toEqual(['explainVariance']);
      rb.destroy();
      appBridge.destroy();
    }
  });

  it('quote-consent card in html-review-panel supports Escape/Cancel focus return and page-anchor fallback when untagged', async () => {
    const savedPayloads: Array<Record<string, unknown>> = [];
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.includes('/html-discussion/pending') && init?.method === 'POST') {
        savedPayloads.push(
          JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<string, unknown>
        );
        return Promise.resolve(makeJsonResponse({ id: 'p-page' }, 201));
      }
      if (url.includes('/html-discussion/pending')) {
        return Promise.resolve(makeJsonResponse({ items: [], currentSeq: 1 }));
      }
      if (url.includes('/html-discussion/presence')) {
        return Promise.resolve(makeJsonResponse({ artifactId: 'art-qc', participants: [] }));
      }
      if (url.includes('/html-discussion')) {
        return Promise.resolve(
          makeJsonResponse({
            artifactId: 'art-qc',
            revision: 1,
            currentSeq: 1,
            viewedSeq: 1,
            targets: [],
            threads: [],
            allowedActions: { canComment: true, canSubmit: true, canClose: false },
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 200));
    }) as unknown as typeof fetch;

    const outsideTrigger = document.createElement('button');
    outsideTrigger.textContent = 'Toolbar';
    document.body.appendChild(outsideTrigger);
    outsideTrigger.focus();

    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.artifactId = 'art-qc';
    panel.viewedSeq = 1;
    panel.entryPath = 'index.html';
    panel.appVersion = true;
    document.body.appendChild(panel);
    await flush(30);
    await panel.updateComplete;

    // Trigger text selection with NO nearest tag
    await panel.handleTextSelectionAction({
      file: 'index.html',
      elementPath: [0, 2],
      quote: 'Private answer snippet',
      prefix: '',
      suffix: '',
      startOffset: 0,
      endOffset: 22,
      rects: [{ x: 10, y: 10, width: 100, height: 18 }],
    });
    await panel.updateComplete;

    const consentCard = panel.shadowRoot?.querySelector('[data-quote-consent-card]') as HTMLElement;
    expect(consentCard).not.toBeNull();
    expect(panel.shadowRoot?.querySelector('[data-quote-approve]')).not.toBeNull();
    expect(panel.shadowRoot?.querySelector('[data-quote-decline]')).not.toBeNull();

    // Pressing Escape dismisses quote consent card and returns focus cleanly
    consentCard.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await flush();
    await panel.updateComplete;
    expect(panel.shadowRoot?.querySelector('[data-quote-consent-card]')).toBeNull();
    expect(document.activeElement).toBe(outsideTrigger);

    // Re-open and Decline -> falls back to page anchor only (no quote, no excerpt)
    const noteDialog = panel.shadowRoot?.querySelector('scion-review-note-dialog') as
      | (HTMLElement & { askHTML: () => Promise<{ body: string } | null> })
      | null;
    noteDialog!.askHTML = vi.fn().mockResolvedValue({ body: 'Page-level feedback' });

    await panel.handleTextSelectionAction({
      file: 'index.html',
      elementPath: [0, 2],
      quote: 'Private answer snippet',
      prefix: '',
      suffix: '',
      startOffset: 0,
      endOffset: 22,
      rects: [{ x: 10, y: 10, width: 100, height: 18 }],
    });
    await panel.updateComplete;

    const declineBtn = panel.shadowRoot?.querySelector('[data-quote-decline]') as HTMLElement;
    declineBtn.click();
    await flush();
    await panel.updateComplete;

    expect(savedPayloads).toHaveLength(1);
    const anchor = savedPayloads[0]?.anchor as Record<string, unknown>;
    expect(anchor.kind).toBe('page');
    expect(anchor.file).toBe('index.html');
    expect(anchor.quote).toBeUndefined();
    expect(anchor.excerpt).toBeUndefined();
    expect(anchor.quoteConsent).toBeUndefined();
  });

  it('cancels pending proposal and rejects stale callbacks when switching from v2 to read-only v1', async () => {
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
          seq: number;
        };
        if (body.seq === 2) {
          return Promise.resolve(
            makeJsonResponse({
              seq: 2,
              ownerDisplayName: 'Forecast Agent',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'b-v2',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
            })
          );
        }
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Forecast Agent',
            actions: [],
            enabled: false,
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    }) as unknown as typeof fetch;

    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      snap = s;
    });
    const mock = makeMockIframe();

    // Mount v2 (current)
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-ver',
      seq: 2,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });
    const v2Port = mock.getPort();
    const v2Boot = mock.getBoot();
    v2Port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: v2Boot.mountId,
      generation: v2Boot.generation,
      type: 'ready',
      correlationId: 'r-v2',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();

    v2Port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: v2Boot.mountId,
      generation: v2Boot.generation,
      type: 'propose',
      correlationId: 'p-v2',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
    });
    await flush();
    expect(snap!.pendingProposal).not.toBeNull();

    // Switch to v1 (older, read-only)
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-ver',
      seq: 1,
      isCurrentVersion: false,
      allowedFiles: ['index.html'],
    });
    expect(snap!.pendingProposal).toBeNull();
    expect(snap!.isCurrentVersion).toBe(false);
    expect(snap!.appEnabled).toBe(false);

    // Stale v2 port propose is rejected
    v2Port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: v2Boot.mountId,
      generation: v2Boot.generation,
      type: 'propose',
      correlationId: 'p-stale-v2',
      payload: { action: 'explainVariance', input: { quarter: 'Q3' } },
    });
    await flush();
    expect(snap!.pendingProposal).toBeNull();

    ctrl.destroy();
  });

  it('refreshActiveRequestStatus checks accepted request by ID and refreshBinding renews expired session', async () => {
    let loadCalls = 0;
    let getCalls = 0;
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        loadCalls += 1;
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Forecast Agent',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: `b-${loadCalls}`,
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        return Promise.resolve(
          makeJsonResponse(
            {
              id: 'req-refresh-1',
              seq: 1,
              state: 'queued',
              revision: 1,
              deadline: new Date(Date.now() + 300_000).toISOString(),
            },
            202
          )
        );
      }
      if (url.includes('/app/requests/req-refresh-1/wait')) {
        return Promise.resolve(
          makeJsonResponse({ error: { code: 'request_failed', message: 'transient' } }, 502)
        );
      }
      if (url.endsWith('/app/requests/req-refresh-1') && (!init?.method || init.method === 'GET')) {
        getCalls += 1;
        return Promise.resolve(
          makeJsonResponse({
            id: 'req-refresh-1',
            seq: 1,
            action: 'explainVariance',
            state: 'completed',
            revision: 3,
            createdAt: new Date().toISOString(),
            deadline: new Date(Date.now() + 300_000).toISOString(),
            result: { explanation: 'Recovered answer via manual refresh' },
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    }) as unknown as typeof fetch;

    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      snap = s;
    });
    const mock = makeMockIframe();
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-ref',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });
    const port = mock.getPort();
    const boot = mock.getBoot();
    port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: boot.mountId,
      generation: boot.generation,
      type: 'ready',
      correlationId: 'r-ref',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();

    port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: boot.mountId,
      generation: boot.generation,
      type: 'propose',
      correlationId: 'p-ref',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
    });
    await flush();

    await ctrl.confirmProposal();
    await flush();
    expect(snap!.statusError).not.toBe('');

    await ctrl.refreshActiveRequestStatus();
    expect(getCalls).toBe(1);
    expect(snap!.activeRequest?.state).toBe('completed');
    expect(snap!.statusError).toBe('');

    await ctrl.refreshBinding();
    expect(loadCalls).toBe(2);
    expect(snap!.bindingExpired).toBe(false);

    ctrl.destroy();
  });
});
