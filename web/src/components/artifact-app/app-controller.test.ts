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

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import {
  ARTIFACTS_APPS_FLAG,
  ARTIFACTS_HTML_REVIEWS_FLAG,
  isFeatureEnabled,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import {
  APP_LOAD_CAPABILITY_ACTION_CONFIRMATION,
  resolveActionConfirmation,
  safeAppErrorMessage,
  validateAndNormalizeAppInput,
  type AppActionContract,
} from '../../client/artifacts-app.js';
import { APP_BRIDGE_PROTOCOL } from './app-bridge.js';
import {
  AUTO_CONFIRM_BURST_LIMIT,
  AUTO_CONFIRM_BURST_WINDOW_MS,
  AUTO_CONFIRM_PAUSED_BURST_REASON,
  PROMPT_FREE_RATE_LIMIT_MESSAGE,
  ArtifactAppController,
  TRANSIENT_SUCCESS_FEEDBACK_MS,
  clearAllAutoConfirmStorage,
  type ArtifactAppStateSnapshot,
} from './app-controller.js';
import { describeCompactAppFeedback } from './app-loader.js';
import './app-confirm-dialog.js';
import './app-panel.js';
import type { ScionAppConfirmDialog } from './app-confirm-dialog.js';
import type { ScionAppPanel } from './app-panel.js';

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
    getPort: () => {
      const call = postMessage.mock.calls[postMessage.mock.calls.length - 1];
      return (call?.[2] as Transferable[])[0] as MessagePort;
    },
    getBoot: () => {
      const call = postMessage.mock.calls[postMessage.mock.calls.length - 1];
      return call?.[0] as { mountId: string; generation: number };
    },
  };
}

function flush(): Promise<void> {
  return new Promise((r) => setTimeout(r, 20));
}

describe('ArtifactAppController & Trusted Chrome', () => {
  const origFetch = globalThis.fetch;

  beforeEach(() => {
    window.__SCION_FEATURES__ = {};
    resetServerFlagStateForTests();
  });

  afterEach(() => {
    globalThis.fetch = origFetch;
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  it('supports all four combinations of hub.artifacts_apps x hub.artifacts_html_reviews independently', () => {
    const combos: Array<[boolean, boolean]> = [
      [false, false],
      [false, true],
      [true, false],
      [true, true],
    ];
    for (const [apps, review] of combos) {
      setFeatureFlag(ARTIFACTS_APPS_FLAG, apps);
      setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, review);
      expect(isFeatureEnabled(ARTIFACTS_APPS_FLAG)).toBe(apps);
      expect(isFeatureEnabled(ARTIFACTS_HTML_REVIEWS_FLAG)).toBe(review);
    }
  });

  it('runs Use -> propose -> trusted confirmation -> 202 receipt -> wait -> plain-text result without leaking answer or binding to frame', async () => {
    let waitCalls = 0;
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Forecast Agent',
            digest: 'sha256-abc',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: 'signed-secret-binding-token',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<
          string,
          unknown
        >;
        expect(body.binding).toBe('signed-secret-binding-token');
        expect(body.action).toBe('explainVariance');
        expect(body.input).toEqual({ quarter: 'Q4' });
        expect(typeof body.operationId).toBe('string');
        return Promise.resolve(
          makeJsonResponse(
            {
              id: 'req-uuid-1',
              seq: 1,
              state: 'queued',
              revision: 1,
              deadline: new Date(Date.now() + 300_000).toISOString(),
            },
            202
          )
        );
      }
      if (url.includes('/app/requests/req-uuid-1/wait')) {
        waitCalls += 1;
        if (waitCalls === 1) {
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        return Promise.resolve(
          makeJsonResponse({
            id: 'req-uuid-1',
            seq: 1,
            action: 'explainVariance',
            state: 'completed',
            revision: 3,
            createdAt: new Date().toISOString(),
            deadline: new Date(Date.now() + 300_000).toISOString(),
            completedAt: new Date().toISOString(),
            result: {
              explanation:
                'Q4 actual (120 seats) exceeded plan (100 seats) by 20 seats. <img src=x onerror=alert(1)>',
            },
          })
        );
      }
      return Promise.resolve(makeJsonResponse({ error: 'unexpected' }, 404));
    });
    globalThis.fetch = fetchMock as unknown as typeof fetch;

    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      snap = s;
    });
    const mock = makeMockIframe();
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-1',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });

    const framePort = mock.getPort();
    const { mountId, generation } = mock.getBoot();
    const frameMessages: Record<string, unknown>[] = [];
    framePort.onmessage = (e: MessageEvent) => {
      frameMessages.push(e.data as Record<string, unknown>);
    };
    framePort.start();

    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type: 'ready',
      correlationId: 'frame:ready',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();

    // Propose action from frame
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type: 'propose',
      correlationId: 'corr-1',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
    });
    await flush();

    expect(snap!.pendingProposal).not.toBeNull();
    expect(snap!.pendingProposal!.ownerDisplayName).toBe('Forecast Agent');
    expect(snap!.pendingProposal!.normalizedInput).toEqual({ quarter: 'Q4' });

    // Competing proposal while dialog open is dropped with declined: busy
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type: 'propose',
      correlationId: 'corr-competing',
      payload: { action: 'explainVariance', input: { quarter: 'Q3' } },
    });
    await flush();
    expect(
      frameMessages.some(
        (m) =>
          m.type === 'declined' &&
          m.correlationId === 'corr-competing' &&
          (m.payload as Record<string, unknown>).reason === 'busy'
      )
    ).toBe(true);

    // Confirm explicitly
    await ctrl.confirmProposal();
    await flush();

    // Verify accepted + completed sent to frame with NO binding, NO requestId, NO answer text
    const acceptedMsg = frameMessages.find(
      (m) => m.type === 'accepted' && m.correlationId === 'corr-1'
    );
    const completedMsg = frameMessages.find(
      (m) => m.type === 'completed' && m.correlationId === 'corr-1'
    );
    expect(acceptedMsg).toBeDefined();
    expect(acceptedMsg!.payload).toEqual({});
    expect(completedMsg).toBeDefined();
    expect(completedMsg!.payload).toEqual({});
    const serializedFrameTraffic = JSON.stringify(frameMessages);
    expect(serializedFrameTraffic).not.toContain('signed-secret-binding-token');
    expect(serializedFrameTraffic).not.toContain('req-uuid-1');
    expect(serializedFrameTraffic).not.toContain('exceeded plan');

    // Render trusted panel and verify plain-text rendering (no injected HTML elements)
    const panel = document.createElement('scion-app-panel') as ScionAppPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 1;
    panel.ownerDisplayName = snap!.ownerDisplayName;
    panel.actions = snap!.actions;
    panel.activeRequest = snap!.activeRequest;
    document.body.appendChild(panel);
    await panel.updateComplete;

    const resultBox = panel.shadowRoot?.querySelector('.result-plain-text');
    expect(resultBox?.textContent).toContain(
      'Q4 actual (120 seats) exceeded plan (100 seats) by 20 seats.'
    );
    expect(resultBox?.textContent).toContain('<img src=x onerror=alert(1)>');
    expect(panel.shadowRoot?.querySelector('img')).toBeNull();

    ctrl.destroy();
  });

  it('cancels unconfirmed proposals on review gestures/mode change while accepted work survives mode switches', async () => {
    globalThis.fetch = vi.fn((input: RequestInfo | URL) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Forecast Agent',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: 'b-1',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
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
      artifactId: 'art-1',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });
    const framePort = mock.getPort();
    const { mountId, generation } = mock.getBoot();
    const frameMessages: Record<string, unknown>[] = [];
    framePort.onmessage = (e: MessageEvent) => {
      frameMessages.push(e.data as Record<string, unknown>);
    };
    framePort.start();

    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type: 'ready',
      correlationId: 'r',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();

    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type: 'propose',
      correlationId: 'p-1',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
    });
    await flush();
    expect(snap!.pendingProposal).not.toBeNull();

    // Review selection/arm cancels unconfirmed proposal
    ctrl.setReviewGestureBlocking(true, 'review_arm');
    await flush();
    expect(snap!.pendingProposal).toBeNull();
    expect(
      frameMessages.some(
        (m) =>
          m.type === 'declined' &&
          m.correlationId === 'p-1' &&
          (m.payload as Record<string, unknown>).reason === 'review_arm'
      )
    ).toBe(true);

    // Clearing review gesture does NOT auto-replay the canceled proposal
    ctrl.setReviewGestureBlocking(false);
    expect(snap!.pendingProposal).toBeNull();

    ctrl.destroy();
  });

  it('offers manual Retry on 503 agent_temporarily_unavailable after a fresh check without auto-replay', async () => {
    let loadCount = 0;
    let postCount = 0;
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        loadCount += 1;
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Forecast Agent',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: `binding-${loadCount}`,
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        postCount += 1;
        if (postCount === 1) {
          return Promise.resolve(
            makeJsonResponse(
              { error: { code: 'agent_temporarily_unavailable', message: 'stopped' } },
              503
            )
          );
        }
        return Promise.resolve(
          makeJsonResponse(
            {
              id: 'req-after-retry',
              seq: 1,
              state: 'completed',
              revision: 2,
              deadline: new Date(Date.now() + 300_000).toISOString(),
            },
            202
          )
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
      artifactId: 'art-1',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });
    const framePort = mock.getPort();
    const { mountId, generation } = mock.getBoot();
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type: 'ready',
      correlationId: 'r',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();

    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type: 'propose',
      correlationId: 'p-503',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
    });
    await flush();

    await ctrl.confirmProposal();
    expect(loadCount).toBe(1);
    expect(postCount).toBe(1);
    expect(snap!.unavailableRetry).toBe(true);
    expect(snap!.pendingProposal).not.toBeNull();

    // Render confirmation dialog to verify Retry button label
    const dialog = document.createElement('scion-app-confirm-dialog') as ScionAppConfirmDialog;
    dialog.open = true;
    dialog.proposal = snap!.pendingProposal;
    dialog.unavailableRetry = snap!.unavailableRetry;
    dialog.errorMessage = snap!.dialogError;
    document.body.appendChild(dialog);
    await dialog.updateComplete;
    expect(dialog.shadowRoot?.querySelector('[data-confirm-submit]')?.textContent?.trim()).toBe(
      'Retry'
    );

    // Manual retry performs fresh POST /load then POST /requests
    await ctrl.manualRetryProposal();
    expect(loadCount).toBe(2);
    expect(postCount).toBe(2);
    expect(snap!.pendingProposal).toBeNull();
    expect(snap!.activeRequest?.id).toBe('req-after-retry');

    ctrl.destroy();
  });

  it('rejects stale mount/version callbacks even when the same file reloads and keeps polling through panel close until remount', async () => {
    let waitAborted = false;
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Forecast Agent',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: 'b-live',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        return Promise.resolve(
          makeJsonResponse(
            {
              id: 'req-poll',
              seq: 1,
              state: 'queued',
              revision: 1,
              deadline: new Date(Date.now() + 300_000).toISOString(),
            },
            202
          )
        );
      }
      if (url.includes('/wait')) {
        return new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener('abort', () => {
            waitAborted = true;
            reject(new DOMException('Aborted', 'AbortError'));
          });
        });
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    }) as unknown as typeof fetch;

    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      snap = s;
    });
    const mock = makeMockIframe();
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-1',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });
    const oldPort = mock.getPort();
    const oldBoot = mock.getBoot();
    oldPort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: oldBoot.mountId,
      generation: oldBoot.generation,
      type: 'ready',
      correlationId: 'r',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();

    oldPort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: oldBoot.mountId,
      generation: oldBoot.generation,
      type: 'propose',
      correlationId: 'p-poll',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
    });
    await flush();

    await ctrl.confirmProposal();
    expect(snap!.polling).toBe(true);

    // Closing panel keeps polling active for a non-terminal request until terminal state or remount
    ctrl.closePanel();
    await flush();
    expect(waitAborted).toBe(false);
    expect(snap!.polling).toBe(true);

    // Remount same file -> aborts stale poll, rejects old port messages, clears previous activeRequest
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-1',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });
    expect(waitAborted).toBe(true);
    expect(snap!.polling).toBe(false);
    expect(snap!.activeRequest).toBeNull();
    oldPort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: oldBoot.mountId,
      generation: oldBoot.generation,
      type: 'propose',
      correlationId: 'stale-propose',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
    });
    await flush();
    expect(snap!.pendingProposal).toBeNull();

    ctrl.destroy();
  });

  it('permits history on older versions while disabling new actions', async () => {
    globalThis.fetch = vi.fn((input: RequestInfo | URL) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Forecast Agent',
            actions: [],
            enabled: false,
          })
        );
      }
      if (url.includes('/app/requests?version=1')) {
        return Promise.resolve(
          makeJsonResponse({
            requests: [
              {
                id: 'hist-1',
                seq: 1,
                action: 'explainVariance',
                state: 'completed',
                revision: 2,
                createdAt: new Date().toISOString(),
                deadline: new Date().toISOString(),
                result: { explanation: 'Historical Q4 answer' },
              },
            ],
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    }) as unknown as typeof fetch;

    const panel = document.createElement('scion-app-panel') as ScionAppPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 1;
    panel.isCurrentVersion = false;
    panel.ownerDisplayName = 'Forecast Agent';
    document.body.appendChild(panel);
    await panel.updateComplete;

    expect(panel.shadowRoot?.querySelector('[data-app-old-version-notice]')).not.toBeNull();
    // History is NOT auto-opened on remount
    expect(panel.shadowRoot?.querySelector('[data-app-history-list]')).toBeNull();

    // Explicit click opens viewer history for version 1
    const toggle = panel.shadowRoot?.querySelector('[data-app-history-toggle]') as HTMLElement;
    toggle.click();
    await flush();
    await panel.updateComplete;

    expect(panel.shadowRoot?.querySelector('[data-app-history-list]')?.textContent).toContain(
      'Historical Q4 answer'
    );
  });

  it('supports zero-input actions end-to-end in validation, controller, and confirm dialog', async () => {
    const GET_STATE_ACTION = {
      name: 'get_state',
      label: 'Get state',
      mode: 'typed',
      input: {},
      output: {
        status: { kind: 'string' as const, type: 'string', maxLength: 200 },
      },
    };

    expect(validateAndNormalizeAppInput(GET_STATE_ACTION, {})).toEqual({
      ok: true,
      normalized: {},
    });
    expect(validateAndNormalizeAppInput(GET_STATE_ACTION, { extra: 'x' })).toEqual({
      ok: false,
      reason: 'invalid_input',
    });

    const postedBodies: unknown[] = [];
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'State Agent',
            digest: 'sha256-state',
            actions: [GET_STATE_ACTION],
            enabled: true,
            binding: 'signed-binding-token',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        postedBodies.push(JSON.parse(typeof init.body === 'string' ? init.body : '{}'));
        return Promise.resolve(
          makeJsonResponse(
            {
              id: 'req-zero-1',
              seq: 1,
              state: 'completed',
              revision: 2,
              deadline: new Date(Date.now() + 60_000).toISOString(),
            },
            202
          )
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
      artifactId: 'art-zero',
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
      correlationId: 'frame:ready',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();

    port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: boot.mountId,
      generation: boot.generation,
      type: 'propose',
      correlationId: 'req-1',
      payload: { action: 'get_state', input: {} },
    });
    await flush();

    expect(snap!.pendingProposal).not.toBeNull();
    expect(snap!.pendingProposal!.normalizedInput).toEqual({});

    const dialog = document.createElement('scion-app-confirm-dialog') as ScionAppConfirmDialog;
    dialog.open = true;
    dialog.proposal = snap!.pendingProposal;
    document.body.appendChild(dialog);
    await dialog.updateComplete;

    expect(dialog.shadowRoot?.querySelector('[data-confirm-fields]')?.textContent?.trim()).toBe(
      'No input fields'
    );
    expect(dialog.shadowRoot?.querySelector('[data-confirm-sr-summary]')?.textContent).toContain(
      'Normalized input fields: none.'
    );

    await ctrl.confirmProposal();
    expect(postedBodies).toHaveLength(1);
    expect(postedBodies[0]).toMatchObject({
      action: 'get_state',
      input: {},
    });

    ctrl.destroy();
  });

  it('maps agent_unavailable to a specific safe error message', () => {
    const msg = safeAppErrorMessage('agent_unavailable');
    expect(msg).not.toBe(safeAppErrorMessage('unknown_code'));
    expect(msg).toContain('unavailable');
  });

  it('surfaces ownerAvailability from POST /app/load and renders upfront unavailable notice in scion-app-panel', async () => {
    for (const availability of ['suspended', 'unavailable'] as const) {
      globalThis.fetch = vi.fn((input: RequestInfo | URL) => {
        const url = reqUrl(input);
        if (url.endsWith('/app/load')) {
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Forecast Agent',
              ownerAvailability: availability,
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-avail',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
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
        artifactId: 'art-1',
        seq: 1,
        isCurrentVersion: true,
        allowedFiles: ['index.html'],
      });
      expect(snap!.ownerAvailability).toBe(availability);
      expect(snap!.panelOpen).toBe(true);

      const panel = document.createElement('scion-app-panel') as ScionAppPanel;
      panel.artifactId = 'art-1';
      panel.viewedSeq = 1;
      panel.isCurrentVersion = true;
      panel.ownerDisplayName = snap!.ownerDisplayName;
      panel.ownerAvailability = snap!.ownerAvailability;
      document.body.appendChild(panel);
      await panel.updateComplete;

      const notice = panel.shadowRoot?.querySelector('[data-app-owner-unavailable]');
      expect(notice).not.toBeNull();
      expect(notice?.getAttribute('data-owner-availability')).toBe(availability);
      if (availability === 'suspended') {
        expect(notice?.textContent).toContain('Forecast Agent is suspended');
      } else {
        expect(notice?.textContent).toContain('Forecast Agent is currently unavailable');
      }

      panel.remove();
      ctrl.destroy();
    }

    // Available and auto_wake owners do not render the unavailable warning notice.
    const autoWakePanel = document.createElement('scion-app-panel') as ScionAppPanel;
    autoWakePanel.artifactId = 'art-1';
    autoWakePanel.viewedSeq = 1;
    autoWakePanel.isCurrentVersion = true;
    autoWakePanel.ownerDisplayName = 'Forecast Agent';
    autoWakePanel.ownerAvailability = 'auto_wake';
    autoWakePanel.polling = true;
    autoWakePanel.activeRequest = {
      id: 'req-wake',
      seq: 1,
      action: 'explainVariance',
      state: 'queued',
      revision: 1,
      createdAt: new Date().toISOString(),
      deadline: new Date(Date.now() + 300_000).toISOString(),
    };
    document.body.appendChild(autoWakePanel);
    await autoWakePanel.updateComplete;

    expect(autoWakePanel.shadowRoot?.querySelector('[data-app-owner-unavailable]')).toBeNull();
    expect(autoWakePanel.shadowRoot?.textContent).toContain('Waking Forecast Agent…');
    autoWakePanel.remove();
  });

  it('hydrates frame state on load after ready and refreshes state on completed action', async () => {
    let loadCount = 0;
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        loadCount += 1;
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Todo Agent',
            digest: 'dig-1',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: 'b-1',
            expiresAt: new Date(Date.now() + 60_000).toISOString(),
            stateScope: 'shared',
            state:
              loadCount === 1
                ? { done: false, title: 'Initial' }
                : { done: true, title: 'Updated' },
            stateRevision: loadCount,
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        return Promise.resolve(
          makeJsonResponse(
            {
              id: 'req-state-1',
              seq: 1,
              state: 'queued',
              revision: 1,
              deadline: new Date(Date.now() + 60_000).toISOString(),
            },
            202
          )
        );
      }
      if (url.includes('/app/requests/req-state-1/wait')) {
        return Promise.resolve(
          makeJsonResponse({
            id: 'req-state-1',
            seq: 1,
            action: 'explainVariance',
            state: 'completed',
            revision: 2,
            createdAt: new Date().toISOString(),
            deadline: new Date(Date.now() + 60_000).toISOString(),
            result: { explanation: 'Private prose never sent to iframe' },
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    }) as unknown as typeof fetch;

    const mock = makeMockIframe();
    const ctrl = new ArtifactAppController(() => {});
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-1',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });
    const boot = mock.getBoot();
    const port = mock.getPort();
    const fromShell: Array<Record<string, unknown>> = [];
    port.onmessage = (e: MessageEvent) => fromShell.push(e.data as Record<string, unknown>);
    port.start();

    // Load finished before ready -> state is pushed as soon as ready arrives.
    port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: boot.mountId,
      generation: boot.generation,
      type: 'ready',
      correlationId: 'frame:ready',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();

    const stateMsgs1 = fromShell.filter((m) => m.type === 'state');
    expect(stateMsgs1).toHaveLength(1);
    expect(stateMsgs1[0].correlationId).toBe('shell:state');
    expect(stateMsgs1[0].payload).toEqual({
      revision: 1,
      state: { done: false, title: 'Initial' },
    });

    // Propose -> confirm -> completed -> refreshes /load -> pushes revision 2 state.
    port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: boot.mountId,
      generation: boot.generation,
      type: 'propose',
      correlationId: 'req-1',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
    });
    await flush();
    await ctrl.confirmProposal();
    await flush();
    await flush();

    const completedMsg = fromShell.find((m) => m.type === 'completed');
    expect(completedMsg?.payload).toEqual({});

    const stateMsgs2 = fromShell.filter((m) => m.type === 'state');
    expect(stateMsgs2).toHaveLength(2);
    expect(stateMsgs2[1].payload).toEqual({
      revision: 2,
      state: { done: true, title: 'Updated' },
    });
    // Ensure private result prose never appears in any Shell->Frame message.
    expect(JSON.stringify(fromShell)).not.toContain('Private prose never sent to iframe');

    ctrl.destroy();
  });
});

describe('Auto-confirm toggle in trusted chrome (ptone/scion#12472)', () => {
  const origFetch = globalThis.fetch;

  beforeEach(() => {
    window.__SCION_FEATURES__ = {};
    resetServerFlagStateForTests();
    window.sessionStorage.clear();
  });

  afterEach(() => {
    globalThis.fetch = origFetch;
    document.body.innerHTML = '';
    window.sessionStorage.clear();
    vi.restoreAllMocks();
  });

  function setupLoadAndRequestFetch(opts?: {
    digest?: string;
    requestState?: 'queued' | 'completed';
    requestStatus?: number;
    requestErrorCode?: string;
    seq?: number;
  }) {
    const digest = opts?.digest ?? 'sha256-v1-digest';
    const seq = opts?.seq ?? 1;
    let postCount = 0;
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq,
            ownerDisplayName: 'Todo Agent',
            digest,
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: 'binding-token-1',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        postCount += 1;
        if (opts?.requestStatus && opts.requestStatus >= 400) {
          return Promise.resolve(
            makeJsonResponse(
              {
                error: {
                  code: opts.requestErrorCode ?? 'request_failed',
                  message: 'failed',
                },
              },
              opts.requestStatus
            )
          );
        }
        return Promise.resolve(
          makeJsonResponse(
            {
              id: `req-${postCount}`,
              seq,
              state: opts?.requestState ?? 'completed',
              revision: 2,
              deadline: new Date(Date.now() + 300_000).toISOString(),
            },
            202
          )
        );
      }
      if (url.includes('/wait')) {
        return new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener('abort', () => {
            reject(new DOMException('Aborted', 'AbortError'));
          });
        });
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    });
    globalThis.fetch = fetchMock as unknown as typeof fetch;
    return { fetchMock, getPostCount: () => postCount };
  }

  async function mountReadyController(opts?: {
    viewerId?: string;
    artifactId?: string;
    seq?: number;
    isCurrentVersion?: boolean;
  }) {
    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      snap = s;
    });
    const mock = makeMockIframe();
    await ctrl.mount(mock.iframe, {
      artifactId: opts?.artifactId ?? 'art-1',
      seq: opts?.seq ?? 1,
      isCurrentVersion: opts?.isCurrentVersion ?? true,
      viewerId: opts?.viewerId ?? 'user-ada',
      allowedFiles: ['index.html'],
    });
    const framePort = mock.getPort();
    const { mountId, generation } = mock.getBoot();
    const frameMessages: Record<string, unknown>[] = [];
    framePort.onmessage = (e: MessageEvent) => {
      frameMessages.push(e.data as Record<string, unknown>);
    };
    framePort.start();
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type: 'ready',
      correlationId: 'frame:ready',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();
    return {
      ctrl,
      getSnap: () => snap!,
      framePort,
      mountId,
      generation,
      frameMessages,
      propose: (correlationId: string, quarter: 'Q1' | 'Q2' | 'Q3' | 'Q4' = 'Q4') => {
        framePort.postMessage({
          protocol: APP_BRIDGE_PROTOCOL,
          mountId,
          generation,
          type: 'propose',
          correlationId,
          payload: { action: 'explainVariance', input: { quarter } },
        });
      },
    };
  }

  it('defaults autoConfirm to OFF, allows toggling only from trusted chrome, and never exposes or lets the iframe influence it', async () => {
    const { getPostCount } = setupLoadAndRequestFetch({ requestState: 'completed' });
    const h = await mountReadyController();

    expect(h.getSnap().autoConfirm).toBe(false);

    // Malicious / unknown iframe messages cannot toggle autoConfirm
    h.framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: h.mountId,
      generation: h.generation,
      type: 'setAutoConfirm',
      correlationId: 'evil-1',
      payload: { enabled: true },
    });
    await flush();
    expect(h.getSnap().autoConfirm).toBe(false);

    // With autoConfirm OFF, propose opens confirmation dialog and does not POST
    h.propose('p-off');
    await flush();
    expect(h.getSnap().pendingProposal).not.toBeNull();
    expect(getPostCount()).toBe(0);
    h.ctrl.cancelPendingProposal('user_declined');

    // Trusted chrome enables autoConfirm -> propose submits directly without dialog
    h.ctrl.setAutoConfirm(true);
    expect(h.getSnap().autoConfirm).toBe(true);
    h.propose('p-on');
    await flush();

    expect(h.getSnap().pendingProposal).toBeNull();
    expect(getPostCount()).toBe(1);
    expect(h.getSnap().activeRequest?.id).toBe('req-1');
    expect(JSON.stringify(h.frameMessages)).not.toContain('autoConfirm');

    h.ctrl.destroy();
  });

  it('scopes sessionStorage by (viewerId, artifactId, seq, manifestDigest), avoids unscoped keys, and purges on teardown', async () => {
    setupLoadAndRequestFetch({ digest: 'digest-A', seq: 1 });
    const h1 = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    h1.ctrl.setAutoConfirm(true);
    expect(
      window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-1:1:digest-A')
    ).toBe('1');
    h1.ctrl.destroy();

    // Same viewer, artifact, seq, digest -> restored on reload
    const hReload = await mountReadyController({
      viewerId: 'user-ada',
      artifactId: 'art-1',
      seq: 1,
    });
    expect(hReload.getSnap().autoConfirm).toBe(true);
    hReload.ctrl.destroy();

    // Different viewer -> OFF (no cross-user leakage)
    const hOtherUser = await mountReadyController({
      viewerId: 'user-bo',
      artifactId: 'art-1',
      seq: 1,
    });
    expect(hOtherUser.getSnap().autoConfirm).toBe(false);
    hOtherUser.ctrl.destroy();

    // Newer version seq=2 -> OFF
    setupLoadAndRequestFetch({ digest: 'digest-A', seq: 2 });
    const hNewSeq = await mountReadyController({
      viewerId: 'user-ada',
      artifactId: 'art-1',
      seq: 2,
    });
    expect(hNewSeq.getSnap().autoConfirm).toBe(false);
    hNewSeq.ctrl.destroy();

    // Different manifestDigest -> OFF
    setupLoadAndRequestFetch({ digest: 'digest-B', seq: 1 });
    const hNewDigest = await mountReadyController({
      viewerId: 'user-ada',
      artifactId: 'art-1',
      seq: 1,
    });
    expect(hNewDigest.getSnap().autoConfirm).toBe(false);
    hNewDigest.ctrl.destroy();

    // Empty viewerId -> strictly in-memory, never writes an unscoped sessionStorage key
    window.sessionStorage.clear();
    setupLoadAndRequestFetch({ digest: 'digest-A', seq: 1 });
    const hAnon = await mountReadyController({ viewerId: '', artifactId: 'art-1', seq: 1 });
    hAnon.ctrl.setAutoConfirm(true);
    expect(hAnon.getSnap().autoConfirm).toBe(true);
    expect(window.sessionStorage.length).toBe(0);

    // Refreshing load with a different manifestDigest resets in-memory autoConfirm even when viewerId is empty
    setupLoadAndRequestFetch({ digest: 'digest-B', seq: 1 });
    await hAnon.ctrl.refreshBinding();
    expect(hAnon.getSnap().autoConfirm).toBe(false);
    expect(window.sessionStorage.length).toBe(0);
    hAnon.ctrl.destroy();

    // clearAllAutoConfirmStorage removes only scion:app:autoconfirm:* keys
    window.sessionStorage.setItem('scion:app:autoconfirm:v1:user-ada:art-1:1:digest-A', '1');
    window.sessionStorage.setItem('unrelated-key', 'keep-me');
    clearAllAutoConfirmStorage();
    expect(
      window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-1:1:digest-A')
    ).toBeNull();
    expect(window.sessionStorage.getItem('unrelated-key')).toBe('keep-me');
  });

  it('preserves Confirm: Off and sessionStorage across closePanel(), runs move to completion without reopening panel, and restores On via setAutoConfirm(false)', async () => {
    let resolveWait: ((res: Response) => void) | null = null;
    let postCount = 0;
    let loadCount = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          loadCount += 1;
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              ownerAvailability: 'available',
              digest: 'digest-close',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-close',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
              stateScope: 'shared',
              state: { board: loadCount > 1 ? 'X--------' : '---------' },
              stateRevision: loadCount,
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          postCount += 1;
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-closed-1',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-closed-1/wait')) {
          return new Promise<Response>((resolve) => {
            resolveWait = resolve;
          });
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    // Stateful app starts collapsed; open panel to set Confirm: Off.
    expect(h.getSnap().panelOpen).toBe(false);
    h.ctrl.openPanel();
    h.ctrl.setAutoConfirm(true);
    expect(h.getSnap().autoConfirm).toBe(true);
    expect(
      window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-1:1:digest-close')
    ).toBe('1');

    // Closing the panel preserves Confirm: Off and sessionStorage.
    h.ctrl.closePanel();
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().autoConfirm).toBe(true);
    expect(
      window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-1:1:digest-close')
    ).toBe('1');

    // Playing a move while panel is closed executes without a prompt and keeps panel closed.
    h.propose('p-closed-1');
    await flush();
    expect(postCount).toBe(1);
    expect(h.getSnap().pendingProposal).toBeNull();
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().activeRequest?.state).toBe('queued');
    expect(h.getSnap().polling).toBe(true);
    expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
      variant: 'progress',
      label: `${EXPLAIN_ACTION.label}…`,
    });

    // Complete the long-poll while panel stays closed.
    resolveWait!(
      makeJsonResponse({
        id: 'req-closed-1',
        seq: 1,
        action: EXPLAIN_ACTION.name,
        state: 'completed',
        revision: 2,
        result: { explanation: 'Move recorded' },
      })
    );
    await flush();
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().autoConfirm).toBe(true);
    expect(h.getSnap().activeRequest?.state).toBe('completed');
    expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
      variant: 'success',
      label: `${EXPLAIN_ACTION.label} · Done`,
    });
    expect(
      h.frameMessages.some((m) => m.type === 'completed' && m.correlationId === 'p-closed-1')
    ).toBe(true);

    // Reopening panel still shows Confirm: Off.
    h.ctrl.openPanel();
    expect(h.getSnap().panelOpen).toBe(true);
    expect(h.getSnap().autoConfirm).toBe(true);
    expect(describeCompactAppFeedback(h.getSnap())).toBeNull();

    // Closing again and tapping toolbar restore (setAutoConfirm(false)) restores On without opening panel.
    h.ctrl.closePanel();
    expect(h.getSnap().panelOpen).toBe(false);
    h.ctrl.setAutoConfirm(false);
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().autoConfirm).toBe(false);
    expect(
      window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-1:1:digest-close')
    ).toBeNull();

    h.ctrl.destroy();
  });

  it('blocks proposals during armed Review when Confirm: Off and panel is closed, then runs one move after exiting Review', async () => {
    const { getPostCount } = setupLoadAndRequestFetch({ requestState: 'completed' });
    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    h.ctrl.setAutoConfirm(true);
    h.ctrl.closePanel();
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().autoConfirm).toBe(true);

    // Armed Review with Confirm: Off and closed panel -> 0 proposals, 0 requests, panel stays closed.
    h.ctrl.setReviewGestureBlocking(true, 'review_arm');
    h.propose('p-armed-square');
    await flush();
    expect(getPostCount()).toBe(0);
    expect(h.getSnap().pendingProposal).toBeNull();
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().autoConfirm).toBe(true);
    expect(
      h.frameMessages.some(
        (m) =>
          m.type === 'declined' &&
          m.correlationId === 'p-armed-square' &&
          (m.payload as Record<string, unknown>).reason === 'review_active'
      )
    ).toBe(true);

    // Exit Review, then play the same square once -> one move, no prompt, panel stays closed through completion.
    h.ctrl.setReviewGestureBlocking(false);
    h.propose('p-play-square');
    await flush();
    expect(getPostCount()).toBe(1);
    expect(h.getSnap().pendingProposal).toBeNull();
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().activeRequest?.state).toBe('completed');

    h.ctrl.destroy();
  });

  it('produces compact closed-panel feedback for progress, auto_wake, completion, and failures', async () => {
    setupLoadAndRequestFetch();
    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    const base = { ...h.getSnap(), panelOpen: false };

    expect(describeCompactAppFeedback({ ...base, panelOpen: true, submitting: true })).toBeNull();
    expect(describeCompactAppFeedback({ ...base, submitting: true })).toMatchObject({
      variant: 'progress',
      label: 'Sending…',
    });
    expect(
      describeCompactAppFeedback({
        ...base,
        statusError: 'Action failed on server.',
      })
    ).toMatchObject({
      variant: 'error',
      label: 'Action failed on server.',
    });
    expect(
      describeCompactAppFeedback({
        ...base,
        polling: true,
        ownerAvailability: 'auto_wake',
        activeRequest: {
          id: 'r1',
          seq: 1,
          action: EXPLAIN_ACTION.name,
          state: 'queued',
          revision: 1,
        },
      })
    ).toMatchObject({
      variant: 'progress',
      label: 'Waking agent…',
    });
    expect(
      describeCompactAppFeedback({
        ...base,
        polling: false,
        activeRequest: {
          id: 'r1-untracked',
          seq: 1,
          action: EXPLAIN_ACTION.name,
          state: 'queued',
          revision: 1,
        },
      })
    ).toBeNull();
    expect(
      describeCompactAppFeedback({
        ...base,
        activeRequest: {
          id: 'r2',
          seq: 1,
          action: EXPLAIN_ACTION.name,
          state: 'failed',
          revision: 2,
          error: 'agent_error',
        },
      })
    ).toMatchObject({
      variant: 'error',
      label: `${EXPLAIN_ACTION.label} · Failed`,
    });
    expect(
      describeCompactAppFeedback({
        ...base,
        autoConfirm: false,
        autoConfirmPausedReason: AUTO_CONFIRM_PAUSED_BURST_REASON,
      })
    ).toMatchObject({
      variant: 'error',
      label: AUTO_CONFIRM_PAUSED_BURST_REASON,
    });
    expect(AUTO_CONFIRM_PAUSED_BURST_REASON).not.toMatch(/auto-confirm/i);

    h.ctrl.destroy();
  });

  it('keeps polling and settles completed state when closing the panel mid-flight on a manually confirmed request', async () => {
    let loadCount = 0;
    let resolveWait: ((res: Response) => void) | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          loadCount += 1;
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              ownerAvailability: 'available',
              digest: 'digest-manual-close',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-manual-close',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
              stateScope: 'shared',
              state: { turn: loadCount },
              stateRevision: loadCount,
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-manual-1',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-manual-1/wait')) {
          return new Promise<Response>((resolve, reject) => {
            resolveWait = resolve;
            init?.signal?.addEventListener('abort', () => {
              reject(new DOMException('aborted', 'AbortError'));
            });
          });
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    expect(h.getSnap().autoConfirm).toBe(false);

    h.propose('p-manual-1');
    await flush();
    expect(h.getSnap().pendingProposal?.correlationId).toBe('p-manual-1');

    await h.ctrl.confirmProposal();
    await flush();
    expect(h.getSnap().panelOpen).toBe(true);
    expect(h.getSnap().polling).toBe(true);
    expect(h.getSnap().activeRequest?.state).toBe('queued');

    // Closing the panel mid-flight keeps polling active and shows live progress feedback.
    h.ctrl.closePanel();
    await flush();
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().polling).toBe(true);
    expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
      variant: 'progress',
      label: `${EXPLAIN_ACTION.label}…`,
    });

    // When /wait settles to completed while closed, bridge receives completed + refreshed state revision 2.
    resolveWait!(
      makeJsonResponse({
        id: 'req-manual-1',
        seq: 1,
        action: EXPLAIN_ACTION.name,
        state: 'completed',
        revision: 2,
        result: { explanation: 'Done while panel closed' },
      })
    );
    await flush();
    await flush();

    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().polling).toBe(false);
    expect(h.getSnap().activeRequest?.state).toBe('completed');
    expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
      variant: 'success',
      label: `${EXPLAIN_ACTION.label} · Done`,
    });
    expect(
      h.frameMessages.some((m) => m.type === 'completed' && m.correlationId === 'p-manual-1')
    ).toBe(true);
    const stateMsgs = h.frameMessages.filter((m) => m.type === 'state');
    expect(stateMsgs).toHaveLength(2);
    expect(stateMsgs[1].payload).toEqual({
      revision: 2,
      state: { turn: 2 },
    });

    h.ctrl.destroy();
  });

  it('settles failure cleanly when closing the panel mid-flight on a manually confirmed request', async () => {
    let resolveWait: ((res: Response) => void) | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              ownerAvailability: 'available',
              digest: 'digest-manual-fail',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-manual-fail',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
              stateScope: 'shared',
              state: { turn: 1 },
              stateRevision: 1,
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-manual-fail',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-manual-fail/wait')) {
          return new Promise<Response>((resolve, reject) => {
            resolveWait = resolve;
            init?.signal?.addEventListener('abort', () => {
              reject(new DOMException('aborted', 'AbortError'));
            });
          });
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    h.propose('p-manual-fail');
    await flush();
    await h.ctrl.confirmProposal();
    await flush();

    h.ctrl.closePanel();
    await flush();
    expect(h.getSnap().polling).toBe(true);

    resolveWait!(
      makeJsonResponse({
        id: 'req-manual-fail',
        seq: 1,
        action: EXPLAIN_ACTION.name,
        state: 'failed',
        revision: 2,
        error: 'cannot_answer',
      })
    );
    await flush();

    expect(h.getSnap().polling).toBe(false);
    expect(h.getSnap().activeRequest?.state).toBe('failed');
    expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
      variant: 'error',
      label: `${EXPLAIN_ACTION.label} · Failed`,
    });
    expect(
      h.frameMessages.some(
        (m) =>
          m.type === 'failed' &&
          m.correlationId === 'p-manual-fail' &&
          (m.payload as Record<string, unknown>).reason === 'cannot_answer'
      )
    ).toBe(true);

    h.ctrl.destroy();
  });

  it('emits terminal bridge signals and refreshes state from refreshActiveRequestStatus() without double-delivery', async () => {
    // Completed case
    let loadCount = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          loadCount += 1;
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              digest: 'digest-refresh-ok',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-refresh-ok',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
              stateScope: 'shared',
              state: { turn: loadCount },
              stateRevision: loadCount,
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-ref-ok',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-ref-ok/wait')) {
          return Promise.resolve(
            makeJsonResponse({ error: { code: 'request_failed', message: 'blip' } }, 502)
          );
        }
        if (url.endsWith('/app/requests/req-ref-ok') && method === 'GET') {
          return Promise.resolve(
            makeJsonResponse({
              id: 'req-ref-ok',
              seq: 1,
              action: EXPLAIN_ACTION.name,
              state: 'completed',
              revision: 2,
              result: { explanation: 'Recovered via refresh' },
            })
          );
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const hOk = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    hOk.propose('p-ref-ok');
    await flush();
    await hOk.ctrl.confirmProposal();
    await flush();
    expect(hOk.getSnap().polling).toBe(false);

    await hOk.ctrl.refreshActiveRequestStatus();
    await flush();
    expect(hOk.getSnap().activeRequest?.state).toBe('completed');
    expect(
      hOk.frameMessages.filter((m) => m.type === 'completed' && m.correlationId === 'p-ref-ok')
    ).toHaveLength(1);
    const okStates = hOk.frameMessages.filter((m) => m.type === 'state');
    expect(okStates).toHaveLength(2);
    expect(okStates[1].payload).toEqual({ revision: 2, state: { turn: 2 } });

    // A second manual refresh on an already-settled request must not double-emit completed.
    await hOk.ctrl.refreshActiveRequestStatus();
    await flush();
    expect(
      hOk.frameMessages.filter((m) => m.type === 'completed' && m.correlationId === 'p-ref-ok')
    ).toHaveLength(1);
    hOk.ctrl.destroy();

    // Failed case
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              digest: 'digest-refresh-fail',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-refresh-fail',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-ref-fail',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-ref-fail/wait')) {
          return Promise.resolve(
            makeJsonResponse({ error: { code: 'request_failed', message: 'blip' } }, 502)
          );
        }
        if (url.endsWith('/app/requests/req-ref-fail') && method === 'GET') {
          return Promise.resolve(
            makeJsonResponse({
              id: 'req-ref-fail',
              seq: 1,
              action: EXPLAIN_ACTION.name,
              state: 'failed',
              revision: 2,
              error: 'cannot_answer',
            })
          );
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const hFail = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    hFail.propose('p-ref-fail');
    await flush();
    await hFail.ctrl.confirmProposal();
    await flush();
    expect(hFail.getSnap().polling).toBe(false);

    await hFail.ctrl.refreshActiveRequestStatus();
    await flush();
    expect(hFail.getSnap().activeRequest?.state).toBe('failed');
    expect(
      hFail.frameMessages.filter(
        (m) =>
          m.type === 'failed' &&
          m.correlationId === 'p-ref-fail' &&
          (m.payload as Record<string, unknown>).reason === 'cannot_answer'
      )
    ).toHaveLength(1);
    hFail.ctrl.destroy();
  });

  it('retries refreshStateFromLoad() once on transient failure and surfaces statusError when exhausted', async () => {
    // Transient single failure -> retry succeeds and pushes state revision 2
    let loadAttempts = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          loadAttempts += 1;
          if (loadAttempts === 2) {
            return Promise.resolve(
              makeJsonResponse({ error: { code: 'request_failed', message: 'transient' } }, 502)
            );
          }
          const rev = loadAttempts === 1 ? 1 : 2;
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              digest: 'digest-retry-ok',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-retry-ok',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
              stateScope: 'shared',
              state: { turn: rev },
              stateRevision: rev,
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-retry-ok',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-retry-ok/wait')) {
          return Promise.resolve(
            makeJsonResponse({
              id: 'req-retry-ok',
              seq: 1,
              action: EXPLAIN_ACTION.name,
              state: 'completed',
              revision: 2,
              result: { explanation: 'OK' },
            })
          );
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const hRetry = await mountReadyController({
      viewerId: 'user-ada',
      artifactId: 'art-1',
      seq: 1,
    });
    hRetry.propose('p-retry-ok');
    await flush();
    await hRetry.ctrl.confirmProposal();
    await flush();
    await flush();

    expect(loadAttempts).toBe(3);
    expect(hRetry.getSnap().statusError).toBe('');
    const retryStates = hRetry.frameMessages.filter((m) => m.type === 'state');
    expect(retryStates).toHaveLength(2);
    expect(retryStates[1].payload).toEqual({ revision: 2, state: { turn: 2 } });
    hRetry.ctrl.destroy();

    // Persistent failure (both attempts fail) -> surfaces statusError
    let failLoadAttempts = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          failLoadAttempts += 1;
          if (failLoadAttempts > 1) {
            return Promise.resolve(
              makeJsonResponse({ error: { code: 'request_failed', message: 'down' } }, 502)
            );
          }
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              digest: 'digest-retry-fail',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-retry-fail',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
              stateScope: 'shared',
              state: { turn: 1 },
              stateRevision: 1,
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-retry-fail',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-retry-fail/wait')) {
          return Promise.resolve(
            makeJsonResponse({
              id: 'req-retry-fail',
              seq: 1,
              action: EXPLAIN_ACTION.name,
              state: 'completed',
              revision: 2,
              result: { explanation: 'OK' },
            })
          );
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const hExhausted = await mountReadyController({
      viewerId: 'user-ada',
      artifactId: 'art-1',
      seq: 1,
    });
    hExhausted.propose('p-retry-fail');
    await flush();
    await hExhausted.ctrl.confirmProposal();
    await flush();
    await flush();

    expect(failLoadAttempts).toBe(3);
    expect(hExhausted.getSnap().statusError).toBe(safeAppErrorMessage('request_failed'));
    hExhausted.ctrl.destroy();
  });

  it('prevents duplicate terminal bridge messages when refreshActiveRequestStatus() races with /wait polling', async () => {
    // 1. /wait settles completed first while an in-flight GET from refreshActiveRequestStatus() is pending.
    let resolveWait1: ((res: Response) => void) | null = null;
    let resolveGet1: ((res: Response) => void) | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              digest: 'digest-race-1',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-race-1',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-race-1',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-race-1/wait')) {
          return new Promise<Response>((resolve, reject) => {
            resolveWait1 = resolve;
            init?.signal?.addEventListener('abort', () => {
              reject(new DOMException('aborted', 'AbortError'));
            });
          });
        }
        if (url.endsWith('/app/requests/req-race-1') && method === 'GET') {
          return new Promise<Response>((resolve) => {
            resolveGet1 = resolve;
          });
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const h1 = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    h1.propose('p-race-1');
    await flush();
    await h1.ctrl.confirmProposal();
    await flush();

    // Start manual refresh while /wait is still in flight so both capture 'p-race-1'.
    const refresh1 = h1.ctrl.refreshActiveRequestStatus();
    await flush();
    expect(resolveGet1).not.toBeNull();

    // /wait delivers completed first.
    resolveWait1!(
      makeJsonResponse({
        id: 'req-race-1',
        seq: 1,
        action: EXPLAIN_ACTION.name,
        state: 'completed',
        revision: 2,
        result: { explanation: 'Done from wait' },
      })
    );
    await flush();
    expect(
      h1.frameMessages.filter((m) => m.type === 'completed' && m.correlationId === 'p-race-1')
    ).toHaveLength(1);

    // Deferred GET resolves with the same completed projection; must not emit a second completed.
    resolveGet1!(
      makeJsonResponse({
        id: 'req-race-1',
        seq: 1,
        action: EXPLAIN_ACTION.name,
        state: 'completed',
        revision: 2,
        result: { explanation: 'Done from get' },
      })
    );
    await refresh1;
    await flush();
    expect(
      h1.frameMessages.filter((m) => m.type === 'completed' && m.correlationId === 'p-race-1')
    ).toHaveLength(1);
    h1.ctrl.destroy();

    // 2. Reverse order: refreshActiveRequestStatus() GET settles completed first while /wait is pending.
    let waitAborted2 = false;
    let resolveGet2: ((res: Response) => void) | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              digest: 'digest-race-2',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-race-2',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-race-2',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-race-2/wait')) {
          return new Promise<Response>((_resolve, reject) => {
            init?.signal?.addEventListener('abort', () => {
              waitAborted2 = true;
              reject(new DOMException('aborted', 'AbortError'));
            });
          });
        }
        if (url.endsWith('/app/requests/req-race-2') && method === 'GET') {
          return new Promise<Response>((resolve) => {
            resolveGet2 = resolve;
          });
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const h2 = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    h2.propose('p-race-2');
    await flush();
    await h2.ctrl.confirmProposal();
    await flush();

    const refresh2 = h2.ctrl.refreshActiveRequestStatus();
    await flush();
    resolveGet2!(
      makeJsonResponse({
        id: 'req-race-2',
        seq: 1,
        action: EXPLAIN_ACTION.name,
        state: 'completed',
        revision: 2,
        result: { explanation: 'Done from get first' },
      })
    );
    await refresh2;
    await flush();
    expect(waitAborted2).toBe(true);
    expect(
      h2.frameMessages.filter((m) => m.type === 'completed' && m.correlationId === 'p-race-2')
    ).toHaveLength(1);
    h2.ctrl.destroy();

    // 3. Failed variant: /wait settles failed first while refreshActiveRequestStatus() GET is in flight.
    let resolveWait3: ((res: Response) => void) | null = null;
    let resolveGet3: ((res: Response) => void) | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Game Agent',
              digest: 'digest-race-3',
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-race-3',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
            })
          );
        }
        if (url.endsWith('/app/requests') && method === 'POST') {
          return Promise.resolve(
            makeJsonResponse(
              {
                id: 'req-race-3',
                seq: 1,
                state: 'queued',
                revision: 1,
                deadline: new Date(Date.now() + 60_000).toISOString(),
              },
              202
            )
          );
        }
        if (url.includes('/app/requests/req-race-3/wait')) {
          return new Promise<Response>((resolve, reject) => {
            resolveWait3 = resolve;
            init?.signal?.addEventListener('abort', () => {
              reject(new DOMException('aborted', 'AbortError'));
            });
          });
        }
        if (url.endsWith('/app/requests/req-race-3') && method === 'GET') {
          return new Promise<Response>((resolve) => {
            resolveGet3 = resolve;
          });
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const h3 = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    h3.propose('p-race-3');
    await flush();
    await h3.ctrl.confirmProposal();
    await flush();

    const refresh3 = h3.ctrl.refreshActiveRequestStatus();
    await flush();
    resolveWait3!(
      makeJsonResponse({
        id: 'req-race-3',
        seq: 1,
        action: EXPLAIN_ACTION.name,
        state: 'failed',
        revision: 2,
        error: 'cannot_answer',
      })
    );
    await flush();
    expect(
      h3.frameMessages.filter(
        (m) =>
          m.type === 'failed' &&
          m.correlationId === 'p-race-3' &&
          (m.payload as Record<string, unknown>).reason === 'cannot_answer'
      )
    ).toHaveLength(1);

    resolveGet3!(
      makeJsonResponse({
        id: 'req-race-3',
        seq: 1,
        action: EXPLAIN_ACTION.name,
        state: 'failed',
        revision: 2,
        error: 'cannot_answer',
      })
    );
    await refresh3;
    await flush();
    expect(
      h3.frameMessages.filter(
        (m) =>
          m.type === 'failed' &&
          m.correlationId === 'p-race-3' &&
          (m.payload as Record<string, unknown>).reason === 'cannot_answer'
      )
    ).toHaveLength(1);
    h3.ctrl.destroy();
  });

  it('does not retry refreshStateFromLoad() on 401/403/404 and applies auth/permission resets', async () => {
    const cases: Array<{ status: number; code: string; disablesApp: boolean }> = [
      { status: 401, code: 'unauthorized', disablesApp: false },
      { status: 403, code: 'forbidden', disablesApp: true },
      { status: 404, code: 'app_disabled', disablesApp: true },
    ];
    for (const tc of cases) {
      window.sessionStorage.clear();
      let loadCalls = 0;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          const url = reqUrl(input);
          const method = (init?.method ?? 'GET').toUpperCase();
          if (url.endsWith('/app/load') && method === 'POST') {
            loadCalls += 1;
            if (loadCalls > 1) {
              return Promise.resolve(
                makeJsonResponse({ error: { code: tc.code, message: tc.code } }, tc.status)
              );
            }
            return Promise.resolve(
              makeJsonResponse({
                seq: 1,
                ownerDisplayName: 'Game Agent',
                digest: `digest-perm-${tc.status}`,
                actions: [EXPLAIN_ACTION],
                enabled: true,
                binding: `binding-perm-${tc.status}`,
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                stateScope: 'shared',
                state: { turn: 1 },
                stateRevision: 1,
              })
            );
          }
          if (url.endsWith('/app/requests') && method === 'POST') {
            return Promise.resolve(
              makeJsonResponse(
                {
                  id: `req-perm-${tc.status}`,
                  seq: 1,
                  state: 'queued',
                  revision: 1,
                  deadline: new Date(Date.now() + 60_000).toISOString(),
                },
                202
              )
            );
          }
          if (url.includes(`/app/requests/req-perm-${tc.status}/wait`)) {
            return Promise.resolve(
              makeJsonResponse({
                id: `req-perm-${tc.status}`,
                seq: 1,
                action: EXPLAIN_ACTION.name,
                state: 'completed',
                revision: 2,
                result: { explanation: 'OK' },
              })
            );
          }
          return Promise.resolve(makeJsonResponse({}, 404));
        })
      );

      const h = await mountReadyController({
        viewerId: 'user-ada',
        artifactId: 'art-1',
        seq: 1,
      });
      h.ctrl.openPanel();
      h.ctrl.setAutoConfirm(true);
      expect(h.getSnap().autoConfirm).toBe(true);
      const storageKey = `scion:app:autoconfirm:v1:user-ada:art-1:1:digest-perm-${tc.status}`;
      expect(window.sessionStorage.getItem(storageKey)).toBe('1');

      h.propose(`p-perm-${tc.status}`);
      await flush();
      await flush();

      // 1 initial load + exactly 1 post-completion refresh attempt (no retry on 401/403/404).
      expect(loadCalls).toBe(2);
      expect(h.getSnap().statusError).toBe(safeAppErrorMessage(tc.code));
      expect(h.getSnap().autoConfirm).toBe(false);
      expect(window.sessionStorage.getItem(storageKey)).toBeNull();
      expect(h.getSnap().appEnabled).toBe(!tc.disablesApp);

      if (tc.disablesApp) {
        h.propose(`p-after-${tc.status}`);
        await flush();
        expect(
          h.frameMessages.some(
            (m) =>
              m.type === 'failed' &&
              m.correlationId === `p-after-${tc.status}` &&
              (m.payload as Record<string, unknown>).reason === 'app_disabled'
          )
        ).toBe(true);
      }

      h.ctrl.destroy();
    }
  });

  it('enforces foreground visibility gate and preserves review-mode blocking precedence', async () => {
    const { getPostCount } = setupLoadAndRequestFetch({ requestState: 'completed' });
    const h = await mountReadyController();
    h.ctrl.setAutoConfirm(true);

    // Background tab -> refuses auto-confirm and opens confirmation dialog instead
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
    h.propose('p-bg');
    await flush();
    expect(getPostCount()).toBe(0);
    expect(h.getSnap().pendingProposal?.correlationId).toBe('p-bg');
    h.ctrl.cancelPendingProposal('user_declined');

    // Foreground tab with review gesture blocking -> declined with review_active
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
    h.ctrl.setReviewGestureBlocking(true, 'review_arm');
    h.propose('p-review');
    await flush();
    expect(getPostCount()).toBe(0);
    expect(
      h.frameMessages.some(
        (m) =>
          m.type === 'declined' &&
          m.correlationId === 'p-review' &&
          (m.payload as Record<string, unknown>).reason === 'review_active'
      )
    ).toBe(true);

    h.ctrl.destroy();
  });

  it('serializes auto-confirmed proposals against non-terminal activeRequest (SEC-12472-3)', async () => {
    const { getPostCount } = setupLoadAndRequestFetch({ requestState: 'queued' });
    const h = await mountReadyController();
    h.ctrl.setAutoConfirm(true);

    // First proposal submits and enters non-terminal queued state
    h.propose('p-1');
    await flush();
    expect(getPostCount()).toBe(1);
    expect(h.getSnap().activeRequest?.state).toBe('queued');

    // Second proposal while activeRequest is non-terminal is declined with busy
    h.propose('p-2');
    await flush();
    expect(getPostCount()).toBe(1);
    expect(h.getSnap().activeRequest?.id).toBe('req-1');
    expect(
      h.frameMessages.some(
        (m) =>
          m.type === 'declined' &&
          m.correlationId === 'p-2' &&
          (m.payload as Record<string, unknown>).reason === 'busy'
      )
    ).toBe(true);

    h.ctrl.destroy();
  });

  it('trips the 10/min burst circuit breaker, clears storage, and falls back to confirmation dialog', async () => {
    const { getPostCount } = setupLoadAndRequestFetch({ requestState: 'completed' });
    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    h.ctrl.setAutoConfirm(true);

    for (let i = 1; i <= AUTO_CONFIRM_BURST_LIMIT; i += 1) {
      h.propose(`burst-${i}`);
      await flush();
    }
    expect(getPostCount()).toBe(AUTO_CONFIRM_BURST_LIMIT);
    expect(h.getSnap().autoConfirm).toBe(true);

    // 11th request within 60s trips circuit breaker
    h.propose('burst-11');
    await flush();
    expect(getPostCount()).toBe(AUTO_CONFIRM_BURST_LIMIT);
    expect(h.getSnap().autoConfirm).toBe(false);
    expect(h.getSnap().autoConfirmPausedReason).toBe(AUTO_CONFIRM_PAUSED_BURST_REASON);
    expect(h.getSnap().pendingProposal?.correlationId).toBe('burst-11');
    expect(
      window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-1:1:sha256-v1-digest')
    ).toBeNull();

    // Explicitly re-enabling auto-confirm resets the burst window so the next request succeeds
    h.ctrl.cancelPendingProposal('user_declined');
    h.ctrl.setAutoConfirm(true);
    expect(h.getSnap().autoConfirm).toBe(true);
    expect(h.getSnap().autoConfirmPausedReason).toBe('');
    h.propose('burst-after-reenable');
    await flush();
    expect(getPostCount()).toBe(AUTO_CONFIRM_BURST_LIMIT + 1);
    expect(h.getSnap().autoConfirm).toBe(true);

    h.ctrl.destroy();
  });

  it('populates pendingProposal on 503 for manual Retry and resets autoConfirm on 401/403/404/409/429 (SEC-12472-1, SEC-12472-3)', async () => {
    // 503 agent_temporarily_unavailable -> dialog opens in manual Retry state, no auto-retry
    const { getPostCount } = setupLoadAndRequestFetch({
      requestStatus: 503,
      requestErrorCode: 'agent_temporarily_unavailable',
    });
    const h503 = await mountReadyController();
    h503.ctrl.setAutoConfirm(true);
    h503.propose('p-503');
    await flush();
    expect(getPostCount()).toBe(1);
    expect(h503.getSnap().unavailableRetry).toBe(true);
    expect(h503.getSnap().pendingProposal?.correlationId).toBe('p-503');
    h503.ctrl.destroy();

    // 401, 403, 404, 409, 429 -> disables autoConfirm and clears sessionStorage
    const resetCases: Array<{ status: number; code: string }> = [
      { status: 401, code: 'unauthorized' },
      { status: 403, code: 'forbidden' },
      { status: 404, code: 'app_disabled' },
      { status: 409, code: 'stale_version' },
      { status: 429, code: 'quota_exceeded' },
    ];
    for (const tc of resetCases) {
      window.sessionStorage.clear();
      setupLoadAndRequestFetch({
        digest: 'digest-err',
        requestStatus: tc.status,
        requestErrorCode: tc.code,
      });
      const hErr = await mountReadyController({
        viewerId: 'user-ada',
        artifactId: 'art-1',
        seq: 1,
      });
      hErr.ctrl.setAutoConfirm(true);
      expect(
        window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-1:1:digest-err')
      ).toBe('1');
      hErr.propose(`p-${tc.status}`);
      await flush();
      expect(hErr.getSnap().autoConfirm).toBe(false);
      expect(
        window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-1:1:digest-err')
      ).toBeNull();
      hErr.ctrl.destroy();
    }
  });

  it('renders toggle and persistent warning bar in <scion-app-panel> only when appEnabled && isCurrentVersion', async () => {
    const panel = document.createElement('scion-app-panel') as ScionAppPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 3;
    panel.isCurrentVersion = true;
    panel.appEnabled = true;
    panel.ownerDisplayName = 'Todo Agent';
    panel.autoConfirm = false;
    document.body.appendChild(panel);
    await panel.updateComplete;

    const toggleBtn = panel.shadowRoot?.querySelector(
      'button[data-app-autoconfirm-toggle]'
    ) as HTMLButtonElement | null;
    expect(toggleBtn).not.toBeNull();
    expect(toggleBtn!.getAttribute('aria-pressed')).toBe('true');
    expect(toggleBtn!.textContent).toContain('Confirm: On');
    expect(toggleBtn!.textContent).not.toMatch(/auto-confirm/i);
    expect(panel.shadowRoot?.querySelector('[data-app-autoconfirm-notice]')).toBeNull();

    const events: boolean[] = [];
    panel.addEventListener('app-panel-autoconfirm-change', (e: Event) => {
      events.push((e as CustomEvent<{ enabled: boolean }>).detail.enabled);
    });
    toggleBtn!.click();
    expect(events).toEqual([true]);

    // Flip to Confirm: Off -> unambiguous Confirm: Off copy + warning bar + Turn on button
    panel.autoConfirm = true;
    await panel.updateComplete;
    expect(toggleBtn!.getAttribute('aria-pressed')).toBe('false');
    expect(toggleBtn!.textContent).toContain('Confirm: Off');
    const notice = panel.shadowRoot?.querySelector('[data-app-autoconfirm-notice]');
    const noticeText = (notice?.textContent ?? '').replace(/\s+/g, ' ').trim();
    expect(noticeText).toContain('Confirm: Off for v3');
    expect(noticeText).toContain('Todo Agent');
    expect(noticeText).not.toMatch(/auto-confirm/i);
    expect(noticeText).not.toContain('Closing this panel turns confirmation back on');

    const turnOnBtn = panel.shadowRoot?.querySelector(
      'button[data-app-confirm-turn-on]'
    ) as HTMLButtonElement | null;
    expect(turnOnBtn).not.toBeNull();
    expect(turnOnBtn!.textContent?.trim()).toBe('Turn on');
    turnOnBtn!.click();
    expect(events).toEqual([true, false]);

    // Older version -> toggle and warning bar hidden
    panel.isCurrentVersion = false;
    await panel.updateComplete;
    expect(panel.shadowRoot?.querySelector('[data-app-autoconfirm-toggle]')).toBeNull();
    expect(panel.shadowRoot?.querySelector('[data-app-autoconfirm-notice]')).toBeNull();
  });

  it('keeps stateful apps collapsed on a clean load and collapses raw response fields behind details', async () => {
    window.sessionStorage.clear();
    globalThis.fetch = vi.fn((input: RequestInfo | URL) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Game Agent',
            ownerAvailability: 'available',
            digest: 'digest-stateful',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: 'binding-stateful',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
            stateScope: 'shared',
            state: { board: '---------' },
            stateRevision: 1,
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
      artifactId: 'art-stateful',
      seq: 1,
      isCurrentVersion: true,
      viewerId: 'user-ada',
      allowedFiles: ['index.html'],
    });
    expect(snap!.stateDeclared).toBe(true);
    expect(snap!.panelOpen).toBe(false);

    // Restored Confirm: Off from sessionStorage keeps stateful panel collapsed (toolbar indicator stays visible).
    ctrl.openPanel();
    ctrl.setAutoConfirm(true);
    expect(snap!.autoConfirm).toBe(true);
    ctrl.destroy();

    let snapReload: ArtifactAppStateSnapshot | null = null;
    const ctrlReload = new ArtifactAppController((s) => {
      snapReload = s;
    });
    const mockReload = makeMockIframe();
    await ctrlReload.mount(mockReload.iframe, {
      artifactId: 'art-stateful',
      seq: 1,
      isCurrentVersion: true,
      viewerId: 'user-ada',
      allowedFiles: ['index.html'],
    });
    expect(snapReload!.panelOpen).toBe(false);
    expect(snapReload!.autoConfirm).toBe(true);
    ctrlReload.destroy();

    // Panel renders Scion host-chrome subtitle and collapses raw result fields when stateDeclared is true.
    const panel = document.createElement('scion-app-panel') as ScionAppPanel;
    panel.artifactId = 'art-stateful';
    panel.viewedSeq = 1;
    panel.isCurrentVersion = true;
    panel.appEnabled = true;
    panel.ownerDisplayName = 'Game Agent';
    panel.stateDeclared = true;
    panel.activeRequest = {
      id: 'req-1',
      seq: 1,
      action: 'explain_row',
      state: 'completed',
      revision: 2,
      result: { ok: true, message: 'Move accepted' },
    };
    document.body.appendChild(panel);
    await panel.updateComplete;

    expect(panel.shadowRoot?.querySelector('[data-app-panel-subtitle]')?.textContent).toContain(
      'Requests sent to Game Agent'
    );
    const details = panel.shadowRoot?.querySelector(
      'details[data-app-result-details]'
    ) as HTMLDetailsElement | null;
    expect(details).not.toBeNull();
    expect(details!.open).toBe(false);
    expect(details!.querySelector('[data-app-result-plain-text]')?.textContent).toContain(
      'Move accepted'
    );

    // Non-stateful apps render result fields expanded without a collapsed <details>.
    panel.stateDeclared = false;
    await panel.updateComplete;
    expect(panel.shadowRoot?.querySelector('details[data-app-result-details]')).toBeNull();
    expect(panel.shadowRoot?.querySelector('[data-app-result-plain-text]')?.textContent).toContain(
      'Move accepted'
    );
    panel.remove();
  });

  it('uses theme-aware warning tokens instead of un-inverted --scion-warning-50 in app panel and confirm dialog', () => {
    const PanelCtor = customElements.get('scion-app-panel') as typeof ScionAppPanel;
    const panelCss = PanelCtor.styles.cssText;
    expect(panelCss).not.toContain('--scion-warning-50');
    expect(panelCss).toContain('var(--scion-warning-bg)');
    expect(panelCss).toContain('var(--scion-warning-border)');
    expect(panelCss).toContain('var(--scion-warning-text)');

    const DialogCtor = customElements.get(
      'scion-app-confirm-dialog'
    ) as typeof ScionAppConfirmDialog;
    const dialogCss = DialogCtor.styles.map((s) => s.cssText).join('\n');
    expect(dialogCss).not.toContain('--scion-warning-50');
    expect(dialogCss).toContain('var(--scion-warning-bg)');
    expect(dialogCss).toContain('var(--scion-warning-border)');
    expect(dialogCss).toContain('var(--scion-warning-text)');
  });

  it('resets autoConfirm, clears old-version storage, bumps mountId/generation, and fences stale v1 frames on v1 -> v2 remount (SEC-12472-2)', async () => {
    const loadPayloads: Array<{ seq: number; mountId: string }> = [];
    let activeDigest = 'digest-v1';
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        if (url.endsWith('/app/load')) {
          const rawBody = typeof init?.body === 'string' ? init.body : '{}';
          const body = JSON.parse(rawBody) as { seq: number; mountId: string };
          loadPayloads.push(body);
          return Promise.resolve(
            makeJsonResponse({
              seq: body.seq,
              ownerDisplayName: 'Todo Agent',
              digest: activeDigest,
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: `binding-v${body.seq}-${body.mountId}`,
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
            })
          );
        }
        return Promise.resolve(makeJsonResponse({ error: 'unexpected' }, 404));
      })
    );

    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-live', seq: 1 });
    h.ctrl.setAutoConfirm(true);
    expect(h.getSnap().autoConfirm).toBe(true);
    const v1Key = 'scion:app:autoconfirm:v1:user-ada:art-live:1:digest-v1';
    expect(window.sessionStorage.getItem(v1Key)).toBe('1');

    // Pre-seed a stale v2 key to prove version-transition remount unconditionally resets autoConfirm.
    const v2Key = 'scion:app:autoconfirm:v1:user-ada:art-live:2:digest-v2';
    window.sessionStorage.setItem(v2Key, '1');

    const v1Port = h.framePort;
    const v1MountId = loadPayloads[0].mountId;

    // Remount controller onto v2 with a fresh iframe.
    activeDigest = 'digest-v2';
    const iframe2 = document.createElement('iframe');
    let v2FramePort: MessagePort | null = null;
    let v2MountId = '';
    Object.defineProperty(iframe2, 'contentWindow', {
      configurable: true,
      value: {
        postMessage(msg: unknown, _origin: string, transfer?: Transferable[]) {
          const m = msg as Record<string, unknown>;
          if (m.type === 'scion.app.v1:bootstrap' && transfer?.[0]) {
            v2MountId = String(m.mountId);
            v2FramePort = transfer[0] as MessagePort;
            v2FramePort.start();
            v2FramePort.postMessage({
              protocol: 'scion.app.v1',
              type: 'ready',
              mountId: v2MountId,
              generation: m.generation,
              correlationId: 'frame:ready',
              payload: { channels: ['app'], file: 'index.html' },
            });
          }
        },
      },
    });
    document.body.appendChild(iframe2);

    await h.ctrl.mount(iframe2, {
      artifactId: 'art-live',
      seq: 2,
      isCurrentVersion: true,
      viewerId: 'user-ada',
      allowedFiles: ['index.html'],
      previousSeq: 1,
      autoConfirmResetReason: 'Confirmation turned back on after update to v2.',
    });
    await flush();

    // Fresh mountId & bumped generation minted a fresh binding.
    expect(loadPayloads).toHaveLength(2);
    expect(loadPayloads[1].seq).toBe(2);
    expect(v2MountId).not.toBe('');
    expect(v2MountId).not.toBe(v1MountId);

    // autoConfirm unconditionally reset to false; old & pre-seeded keys cleared; reason surfaced.
    expect(h.getSnap().autoConfirm).toBe(false);
    expect(h.getSnap().autoConfirmPausedReason).toBe(
      'Confirmation turned back on after update to v2.'
    );
    expect(window.sessionStorage.getItem(v1Key)).toBeNull();
    expect(window.sessionStorage.getItem(v2Key)).toBeNull();

    // Late message from v1 port is fenced and cannot open a proposal on v2.
    v1Port.postMessage({
      protocol: 'scion.app.v1',
      type: 'propose',
      mountId: v1MountId,
      generation: 1,
      correlationId: 'late-v1-msg',
      payload: { action: 'add_item', input: { title: 'stale' } },
    });
    await flush();
    expect(h.getSnap().pendingProposal).toBeNull();

    // closePanel() and setAutoConfirm(true) invariants remain intact.
    h.ctrl.closePanel();
    expect(h.getSnap().panelOpen).toBe(false);
    h.ctrl.setAutoConfirm(true);
    expect(h.getSnap().autoConfirm).toBe(false);

    h.ctrl.destroy();
    iframe2.remove();
  });

  it('resets autoConfirm on manifestDigest change and exposes reviewGestureBlocking on snapshot', async () => {
    let digest = 'digest-a';
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = reqUrl(input);
        if (url.endsWith('/app/load')) {
          return Promise.resolve(
            makeJsonResponse({
              seq: 1,
              ownerDisplayName: 'Todo Agent',
              digest,
              actions: [EXPLAIN_ACTION],
              enabled: true,
              binding: 'binding-token-1',
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
            })
          );
        }
        return Promise.resolve(makeJsonResponse({ error: 'unexpected' }, 404));
      })
    );

    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-dig', seq: 1 });
    h.ctrl.setAutoConfirm(true);
    expect(h.getSnap().autoConfirm).toBe(true);
    expect(
      window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-dig:1:digest-a')
    ).toBe('1');

    // Refresh binding with a changed manifestDigest -> autoConfirm resets unconditionally.
    digest = 'digest-b';
    await h.ctrl.refreshBinding();
    expect(h.getSnap().autoConfirm).toBe(false);
    expect(h.getSnap().autoConfirmPausedReason).toContain('manifest changed');
    expect(
      window.sessionStorage.getItem('scion:app:autoconfirm:v1:user-ada:art-dig:1:digest-a')
    ).toBeNull();

    // reviewGestureBlocking is exposed on snapshot and updates when toggled.
    expect(h.getSnap().reviewGestureBlocking).toBe(false);
    h.ctrl.setReviewGestureBlocking(true, 'review_arm');
    expect(h.getSnap().reviewGestureBlocking).toBe(true);
    h.ctrl.setReviewGestureBlocking(false);
    expect(h.getSnap().reviewGestureBlocking).toBe(false);

    h.ctrl.destroy();
  });

  it('syncLoadResponse updates owner readiness fields without overwriting the mounted binding, mountId, expiry, or actions', async () => {
    const requestBodies: Array<{ binding: string; mountId: string; action: string }> = [];
    let initialMountId = '';
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        const parsed = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
          mountId: string;
        };
        initialMountId = parsed.mountId;
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerAgentId: 'agent-1',
            ownerDisplayName: 'Todo Agent',
            ownerAvailability: 'suspended',
            ownerWaking: false,
            canResumeOwner: false,
            digest: 'sha256-mount-digest',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            canModify: true,
            binding: 'binding-mount-A',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        requestBodies.push(
          JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
            binding: string;
            mountId: string;
            action: string;
          }
        );
        return Promise.resolve(
          makeJsonResponse(
            {
              id: 'req-sync-1',
              seq: 1,
              state: 'completed',
              revision: 2,
              deadline: new Date(Date.now() + 300_000).toISOString(),
            },
            202
          )
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    }) as unknown as typeof fetch;

    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-sync', seq: 1 });
    expect(h.getSnap().ownerAvailability).toBe('suspended');
    expect(h.getSnap().canResumeOwner).toBe(false);
    expect(initialMountId).not.toBe('');

    // Simulate a readiness probe response minted for a different mountId with a
    // distinct binding, short expiry, different digest, and empty actions.
    h.ctrl.syncLoadResponse({
      seq: 1,
      currentSeq: 1,
      ownerAgentId: 'agent-1',
      ownerDisplayName: 'Todo Agent',
      ownerAvailability: 'available',
      ownerWaking: false,
      canResumeOwner: true,
      digest: 'sha256-probe-digest',
      actions: [],
      enabled: true,
      canModify: false,
      binding: 'binding-readiness-probe-B',
      expiresAt: new Date(Date.now() + 10).toISOString(),
    });

    // Owner fields update immediately, while mount actions and binding expiry stay intact.
    expect(h.getSnap().ownerAvailability).toBe('available');
    expect(h.getSnap().canResumeOwner).toBe(true);
    expect(h.getSnap().actions).toHaveLength(1);
    expect(h.getSnap().canModify).toBe(true);

    // Wait past the probe's 10ms expiry to confirm the mount's expiry timer was not replaced.
    await new Promise((r) => setTimeout(r, 30));
    expect(h.getSnap().bindingExpired).toBe(false);

    // A subsequent propose + confirm still sends the original mounted binding and mountId.
    h.propose('corr-sync-1', 'Q4');
    await vi.waitFor(() => {
      expect(h.getSnap().pendingProposal).not.toBeNull();
    });
    await h.ctrl.confirmProposal();

    expect(requestBodies).toHaveLength(1);
    expect(requestBodies[0].binding).toBe('binding-mount-A');
    expect(requestBodies[0].mountId).toBe(initialMountId);

    h.ctrl.destroy();
  });

  it('auto-clears transient Done badge after timeout while keeping Confirm: Off and closed panel, and clears immediately when another action starts', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    const flushPort = async (): Promise<void> => {
      await new Promise<void>((r) => setImmediate(r));
      await new Promise<void>((r) => setImmediate(r));
    };
    try {
      let postCount = 0;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          const url = reqUrl(input);
          const method = (init?.method ?? 'GET').toUpperCase();
          if (url.endsWith('/app/load') && method === 'POST') {
            return Promise.resolve(
              makeJsonResponse({
                seq: 1,
                ownerDisplayName: 'Todo Agent',
                ownerAvailability: 'available',
                digest: 'digest-transient',
                actions: [EXPLAIN_ACTION],
                enabled: true,
                binding: 'binding-transient',
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                stateScope: 'shared',
                state: { count: postCount },
                stateRevision: postCount + 1,
              })
            );
          }
          if (url.endsWith('/app/requests') && method === 'POST') {
            postCount += 1;
            return Promise.resolve(
              makeJsonResponse(
                {
                  id: `req-transient-${postCount}`,
                  seq: 1,
                  action: EXPLAIN_ACTION.name,
                  state: 'completed',
                  revision: 2,
                  deadline: new Date(Date.now() + 60_000).toISOString(),
                },
                200
              )
            );
          }
          return Promise.resolve(makeJsonResponse({}, 404));
        })
      );

      const mountP = mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
      await flushPort();
      await vi.advanceTimersByTimeAsync(25);
      const h = await mountP;
      h.ctrl.openPanel();
      h.ctrl.setAutoConfirm(true);
      h.ctrl.closePanel();
      expect(h.getSnap().panelOpen).toBe(false);
      expect(h.getSnap().autoConfirm).toBe(true);

      // Request 1 succeeds -> green Done badge visible while panel stays closed.
      h.propose('corr-done-1');
      await flushPort();
      expect(postCount).toBe(1);
      expect(h.getSnap().panelOpen).toBe(false);
      expect(h.getSnap().autoConfirm).toBe(true);
      expect(h.getSnap().completedFeedbackVisible).toBe(true);
      expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
        variant: 'success',
        label: `${EXPLAIN_ACTION.label} · Done`,
      });

      // After TRANSIENT_SUCCESS_FEEDBACK_MS -> Done clears, Confirm: Off and closed panel preserved.
      await vi.advanceTimersByTimeAsync(TRANSIENT_SUCCESS_FEEDBACK_MS);
      expect(h.getSnap().completedFeedbackVisible).toBe(false);
      expect(describeCompactAppFeedback(h.getSnap())).toBeNull();
      expect(h.getSnap().autoConfirm).toBe(true);
      expect(h.getSnap().panelOpen).toBe(false);
      // activeRequest remains available when panel is opened later.
      expect(h.getSnap().activeRequest?.state).toBe('completed');

      // Request 2 succeeds -> starting another action before timeout clears Done immediately.
      h.propose('corr-done-2');
      await flushPort();
      expect(postCount).toBe(2);
      expect(h.getSnap().completedFeedbackVisible).toBe(true);
      expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
        variant: 'success',
        label: `${EXPLAIN_ACTION.label} · Done`,
      });

      // Even a blocked/declined next action clears stale Done immediately (before 4s elapses).
      h.ctrl.setReviewGestureBlocking(true, 'review_arm');
      h.propose('corr-blocked-3');
      await flushPort();
      expect(h.getSnap().completedFeedbackVisible).toBe(false);
      expect(describeCompactAppFeedback(h.getSnap())).toBeNull();

      h.ctrl.destroy();
    } finally {
      vi.useRealTimers();
    }
  });

  it('never auto-clears failure or rate_limited compact badges after timeout', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    const flushPort = async (): Promise<void> => {
      await new Promise<void>((r) => setImmediate(r));
      await new Promise<void>((r) => setImmediate(r));
    };
    try {
      let mode: 'failed' | 'rate_limited' = 'failed';
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          const url = reqUrl(input);
          const method = (init?.method ?? 'GET').toUpperCase();
          if (url.endsWith('/app/load') && method === 'POST') {
            return Promise.resolve(
              makeJsonResponse({
                seq: 1,
                ownerDisplayName: 'Todo Agent',
                ownerAvailability: 'available',
                digest: 'digest-fail-persist',
                actions: [EXPLAIN_ACTION],
                enabled: true,
                binding: 'binding-fail-persist',
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                stateScope: 'shared',
                state: { count: 1 },
                stateRevision: 1,
              })
            );
          }
          if (url.endsWith('/app/requests') && method === 'POST') {
            if (mode === 'rate_limited') {
              return Promise.resolve(makeJsonResponse({ code: 'rate_limited' }, 429));
            }
            return Promise.resolve(
              makeJsonResponse(
                {
                  id: 'req-fail-persist',
                  seq: 1,
                  state: 'queued',
                  revision: 1,
                  deadline: new Date(Date.now() + 60_000).toISOString(),
                },
                202
              )
            );
          }
          if (url.includes('/app/requests/req-fail-persist/wait')) {
            return Promise.resolve(
              makeJsonResponse({
                id: 'req-fail-persist',
                seq: 1,
                action: EXPLAIN_ACTION.name,
                state: 'failed',
                revision: 2,
                error: 'cannot_answer',
              })
            );
          }
          return Promise.resolve(makeJsonResponse({}, 404));
        })
      );

      const mountP = mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
      await flushPort();
      await vi.advanceTimersByTimeAsync(25);
      const h = await mountP;
      h.ctrl.openPanel();
      h.ctrl.setAutoConfirm(true);
      h.ctrl.closePanel();

      // Failed request badge persists well past TRANSIENT_SUCCESS_FEEDBACK_MS.
      h.propose('corr-fail-1');
      await flushPort();
      expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
        variant: 'error',
        label: `${EXPLAIN_ACTION.label} · Failed`,
      });
      await vi.advanceTimersByTimeAsync(TRANSIENT_SUCCESS_FEEDBACK_MS * 3);
      expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
        variant: 'error',
        label: `${EXPLAIN_ACTION.label} · Failed`,
      });

      // rate_limited (429) error badge also never auto-clears.
      mode = 'rate_limited';
      h.propose('corr-rate-2');
      await flushPort();
      const rateFeedback = describeCompactAppFeedback(h.getSnap());
      expect(rateFeedback?.variant).toBe('error');
      await vi.advanceTimersByTimeAsync(TRANSIENT_SUCCESS_FEEDBACK_MS * 3);
      expect(describeCompactAppFeedback(h.getSnap())).toEqual(rateFeedback);

      h.ctrl.destroy();
    } finally {
      vi.useRealTimers();
    }
  });

  it('timer order A (expiry timer fires first): suppresses Done, emits binding_expired (not app_disabled), keeps closed-panel Reconnect reachable, and never auto-resubmits', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    const flushPort = async (): Promise<void> => {
      await new Promise<void>((r) => setImmediate(r));
      await new Promise<void>((r) => setImmediate(r));
    };
    try {
      let loadCount = 0;
      let loadShouldFail = false;
      let postCount = 0;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          const url = reqUrl(input);
          const method = (init?.method ?? 'GET').toUpperCase();
          if (url.endsWith('/app/load') && method === 'POST') {
            loadCount += 1;
            if (loadShouldFail) {
              return Promise.reject(new TypeError('offline'));
            }
            return Promise.resolve(
              makeJsonResponse({
                seq: 1,
                ownerDisplayName: 'Todo Agent',
                ownerAvailability: 'available',
                digest: 'digest-order-a',
                actions: [EXPLAIN_ACTION],
                enabled: true,
                binding: `binding-a-${loadCount}`,
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                stateScope: 'shared',
                state: { items: loadCount },
                stateRevision: loadCount,
              })
            );
          }
          if (url.endsWith('/app/requests') && method === 'POST') {
            postCount += 1;
            return Promise.resolve(
              makeJsonResponse(
                {
                  id: `req-a-${postCount}`,
                  seq: 1,
                  action: EXPLAIN_ACTION.name,
                  state: 'completed',
                  revision: 2,
                  deadline: new Date(Date.now() + 60_000).toISOString(),
                },
                200
              )
            );
          }
          return Promise.resolve(makeJsonResponse({}, 404));
        })
      );

      const mountP = mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
      await flushPort();
      await vi.advanceTimersByTimeAsync(25);
      const h = await mountP;
      h.ctrl.openPanel();
      h.ctrl.setAutoConfirm(true);
      h.ctrl.closePanel();

      // Request 1 succeeds -> Done visible.
      h.propose('corr-a-1');
      await flushPort();
      expect(postCount).toBe(1);
      expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
        variant: 'success',
        label: `${EXPLAIN_ACTION.label} · Done`,
      });

      // Advance past 5-minute TTL so bindingExpiryTimer fires first (while offline).
      loadShouldFail = true;
      await vi.advanceTimersByTimeAsync(301_000);
      expect(h.getSnap().bindingExpired).toBe(true);
      expect(h.getSnap().appEnabled).toBe(false);
      expect(h.getSnap().autoConfirm).toBe(false);
      expect(h.getSnap().panelOpen).toBe(false);
      expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
        variant: 'error',
        actionLabel: 'Reconnect',
        actionKind: 'reconnect',
      });
      expect(describeCompactAppFeedback(h.getSnap())?.detail).toMatch(/no action was sent/i);

      // Request 2 proposed while expired -> frame receives binding_expired (NOT app_disabled); Hub never receives request 2.
      h.propose('corr-a-2');
      await flushPort();
      expect(postCount).toBe(1);
      const failMsg = h.frameMessages.find(
        (m) => m.type === 'failed' && m.correlationId === 'corr-a-2'
      );
      expect(failMsg).toBeDefined();
      expect((failMsg!.payload as Record<string, unknown>).reason).toBe('binding_expired');
      // Closed-panel Reconnect stays reachable after failed recovery and stale Done remains suppressed.
      expect(h.getSnap().panelOpen).toBe(false);
      expect(h.getSnap().bindingExpired).toBe(true);
      expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
        variant: 'error',
        actionLabel: 'Reconnect',
        actionKind: 'reconnect',
      });

      // Network recovers -> user clicks Reconnect (refreshBinding) -> renews binding + pushes saved state, ZERO auto-resubmit.
      loadShouldFail = false;
      await h.ctrl.refreshBinding();
      await flushPort();
      expect(h.getSnap().bindingExpired).toBe(false);
      expect(h.getSnap().appEnabled).toBe(true);
      expect(h.getSnap().autoConfirm).toBe(false);
      expect(h.getSnap().panelOpen).toBe(false);
      expect(postCount).toBe(1);
      const stateMsgs = h.frameMessages.filter((m) => m.type === 'state');
      expect(stateMsgs[stateMsgs.length - 1].payload).toEqual({
        revision: loadCount,
        state: { items: loadCount },
      });

      h.ctrl.destroy();
    } finally {
      vi.useRealTimers();
    }
  });

  it('timer order B (proposal rejected by clock before expiry timer fires): emits binding_expired (not app_disabled), suppresses Done, and never auto-resubmits', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    const flushPort = async (): Promise<void> => {
      await new Promise<void>((r) => setImmediate(r));
      await new Promise<void>((r) => setImmediate(r));
    };
    try {
      let loadCount = 0;
      let postCount = 0;
      const baseNow = Date.now();
      vi.setSystemTime(baseNow);
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          const url = reqUrl(input);
          const method = (init?.method ?? 'GET').toUpperCase();
          if (url.endsWith('/app/load') && method === 'POST') {
            loadCount += 1;
            return Promise.resolve(
              makeJsonResponse({
                seq: 1,
                ownerDisplayName: 'Todo Agent',
                ownerAvailability: 'available',
                digest: 'digest-order-b',
                actions: [EXPLAIN_ACTION],
                enabled: true,
                binding: `binding-b-${loadCount}`,
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                stateScope: 'shared',
                state: { items: loadCount },
                stateRevision: loadCount,
              })
            );
          }
          if (url.endsWith('/app/requests') && method === 'POST') {
            postCount += 1;
            return Promise.resolve(
              makeJsonResponse(
                {
                  id: `req-b-${postCount}`,
                  seq: 1,
                  action: EXPLAIN_ACTION.name,
                  state: 'completed',
                  revision: 2,
                  deadline: new Date(Date.now() + 60_000).toISOString(),
                },
                200
              )
            );
          }
          return Promise.resolve(makeJsonResponse({}, 404));
        })
      );

      const mountP = mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
      await flushPort();
      await vi.advanceTimersByTimeAsync(25);
      const h = await mountP;
      h.ctrl.openPanel();
      h.ctrl.setAutoConfirm(true);
      h.ctrl.closePanel();

      // Request 1 succeeds -> Done visible.
      h.propose('corr-b-1');
      await flushPort();
      expect(postCount).toBe(1);
      expect(h.getSnap().completedFeedbackVisible).toBe(true);

      // Jump wall clock past 5-minute TTL WITHOUT firing bindingExpiryTimer (simulating throttled timer).
      vi.setSystemTime(baseNow + 301_000);
      expect(h.getSnap().bindingExpired).toBe(false);

      // Request 2 arrives -> rejected by clock with binding_expired (NOT app_disabled), Done cleared immediately.
      h.propose('corr-b-2');
      await flushPort();
      expect(h.getSnap().completedFeedbackVisible).toBe(false);
      expect(h.getSnap().autoConfirm).toBe(false);
      const failMsg = h.frameMessages.find(
        (m) => m.type === 'failed' && m.correlationId === 'corr-b-2'
      );
      expect(failMsg).toBeDefined();
      expect((failMsg!.payload as Record<string, unknown>).reason).toBe('binding_expired');

      // Single-flight recovery runs and succeeds, refreshing saved state, while request 2 is NEVER auto-resubmitted.
      expect(loadCount).toBe(2);
      expect(postCount).toBe(1);
      expect(h.getSnap().bindingExpired).toBe(false);
      expect(h.getSnap().appEnabled).toBe(true);
      expect(h.getSnap().autoConfirm).toBe(false);
      const stateMsgs = h.frameMessages.filter((m) => m.type === 'state');
      expect(stateMsgs[stateMsgs.length - 1].payload).toEqual({
        revision: 2,
        state: { items: 2 },
      });

      h.ctrl.destroy();
    } finally {
      vi.useRealTimers();
    }
  });

  it('recovers session and saved state via single-flight /app/load on visibilitychange and pageshow foreground return', async () => {
    let loadCount = 0;
    let resolvePendingLoad: ((res: Response) => void) | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = reqUrl(input);
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST') {
          loadCount += 1;
          const payload = {
            seq: 1,
            ownerDisplayName: 'Todo Agent',
            ownerAvailability: 'available',
            digest: 'digest-fg',
            actions: [EXPLAIN_ACTION],
            enabled: true,
            binding: `binding-fg-${loadCount}`,
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
            stateScope: 'shared',
            state: { synced: loadCount },
            stateRevision: loadCount,
          };
          if (loadCount === 2) {
            return new Promise<Response>((resolve) => {
              resolvePendingLoad = resolve;
            });
          }
          return Promise.resolve(makeJsonResponse(payload));
        }
        return Promise.resolve(makeJsonResponse({}, 404));
      })
    );

    const h = await mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
    expect(loadCount).toBe(1);

    // Hide then show + bfcache pageshow back-to-back -> single-flight (only 1 recovery /app/load).
    const visSpy = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
    document.dispatchEvent(new Event('visibilitychange'));
    visSpy.mockReturnValue('visible');
    document.dispatchEvent(new Event('visibilitychange'));
    const pageShow = new Event('pageshow') as PageTransitionEvent;
    Object.defineProperty(pageShow, 'persisted', { value: true });
    window.dispatchEvent(pageShow);

    expect(loadCount).toBe(2);
    expect(h.getSnap().sessionRecovering).toBe(true);
    expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
      variant: 'progress',
      label: 'Reconnecting…',
    });

    resolvePendingLoad!(
      makeJsonResponse({
        seq: 1,
        ownerDisplayName: 'Todo Agent',
        ownerAvailability: 'available',
        digest: 'digest-fg',
        actions: [EXPLAIN_ACTION],
        enabled: true,
        binding: 'binding-fg-2',
        expiresAt: new Date(Date.now() + 300_000).toISOString(),
        stateScope: 'shared',
        state: { synced: 2 },
        stateRevision: 2,
      })
    );
    await flush();

    expect(h.getSnap().sessionRecovering).toBe(false);
    expect(h.getSnap().bindingExpired).toBe(false);
    const stateMsgs = h.frameMessages.filter((m) => m.type === 'state');
    expect(stateMsgs[stateMsgs.length - 1].payload).toEqual({
      revision: 2,
      state: { synced: 2 },
    });

    // Subsequent pageshow after first recovery settles triggers a fresh recovery.
    window.dispatchEvent(pageShow);
    await flush();
    expect(loadCount).toBe(3);

    visSpy.mockRestore();
    h.ctrl.destroy();
  });

  it('does not offer Reconnect when recovery /app/load succeeds with enabled: false (disabled or superseded version)', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    const flushPort = async (): Promise<void> => {
      await new Promise<void>((r) => setImmediate(r));
      await new Promise<void>((r) => setImmediate(r));
    };
    try {
      let loadCount = 0;
      let postCount = 0;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          const url = reqUrl(input);
          const method = (init?.method ?? 'GET').toUpperCase();
          if (url.endsWith('/app/load') && method === 'POST') {
            loadCount += 1;
            if (loadCount === 1) {
              return Promise.resolve(
                makeJsonResponse({
                  seq: 1,
                  currentSeq: 1,
                  ownerDisplayName: 'Todo Agent',
                  ownerAvailability: 'available',
                  digest: 'digest-superseded',
                  actions: [EXPLAIN_ACTION],
                  enabled: true,
                  binding: 'binding-superseded-1',
                  expiresAt: new Date(Date.now() + 300_000).toISOString(),
                  stateScope: 'shared',
                  state: { items: 1 },
                  stateRevision: 1,
                })
              );
            }
            // Successful /app/load returning enabled: false (version superseded by v2).
            return Promise.resolve(
              makeJsonResponse({
                seq: 1,
                currentSeq: 2,
                ownerDisplayName: 'Todo Agent',
                ownerAvailability: 'available',
                digest: 'digest-superseded',
                actions: [EXPLAIN_ACTION],
                enabled: false,
              })
            );
          }
          if (url.endsWith('/app/requests') && method === 'POST') {
            postCount += 1;
            return Promise.resolve(
              makeJsonResponse(
                {
                  id: `req-sup-${postCount}`,
                  seq: 1,
                  action: EXPLAIN_ACTION.name,
                  state: 'completed',
                  revision: 2,
                  deadline: new Date(Date.now() + 60_000).toISOString(),
                },
                200
              )
            );
          }
          return Promise.resolve(makeJsonResponse({}, 404));
        })
      );

      const mountP = mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
      await flushPort();
      await vi.advanceTimersByTimeAsync(25);
      const h = await mountP;
      h.ctrl.openPanel();
      h.ctrl.setAutoConfirm(true);
      h.ctrl.closePanel();

      // Request 1 succeeds -> Done visible.
      h.propose('corr-sup-1');
      await flushPort();
      expect(postCount).toBe(1);
      expect(describeCompactAppFeedback(h.getSnap())).toMatchObject({
        variant: 'success',
        label: `${EXPLAIN_ACTION.label} · Done`,
      });

      // Session expires -> foreground return triggers /app/load which succeeds with enabled: false.
      await vi.advanceTimersByTimeAsync(301_000);
      expect(h.getSnap().bindingExpired).toBe(true);
      expect(describeCompactAppFeedback(h.getSnap())?.actionLabel).toBe('Reconnect');

      const visSpy = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
      document.dispatchEvent(new Event('visibilitychange'));
      visSpy.mockReturnValue('visible');
      document.dispatchEvent(new Event('visibilitychange'));
      await flushPort();

      // Genuinely disabled/superseded version must NOT keep offering Reconnect or stale Done.
      expect(loadCount).toBe(2);
      expect(h.getSnap().appEnabled).toBe(false);
      expect(h.getSnap().bindingExpired).toBe(false);
      expect(h.getSnap().observedCurrentSeq).toBe(2);
      expect(describeCompactAppFeedback(h.getSnap())).toBeNull();

      // Subsequent proposal on a genuinely disabled version emits app_disabled (not binding_expired).
      h.propose('corr-sup-2');
      await flushPort();
      expect(postCount).toBe(1);
      const failMsg = h.frameMessages.find(
        (m) => m.type === 'failed' && m.correlationId === 'corr-sup-2'
      );
      expect(failMsg).toBeDefined();
      expect((failMsg!.payload as Record<string, unknown>).reason).toBe('app_disabled');

      visSpy.mockRestore();
      h.ctrl.destroy();
    } finally {
      vi.useRealTimers();
    }
  });

  it('cleans up transient success timer and foreground resume listeners on invalidate() and destroy()', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    const flushPort = async (): Promise<void> => {
      await new Promise<void>((r) => setImmediate(r));
      await new Promise<void>((r) => setImmediate(r));
    };
    try {
      let loadCount = 0;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          const url = reqUrl(input);
          const method = (init?.method ?? 'GET').toUpperCase();
          if (url.endsWith('/app/load') && method === 'POST') {
            loadCount += 1;
            return Promise.resolve(
              makeJsonResponse({
                seq: 1,
                ownerDisplayName: 'Todo Agent',
                ownerAvailability: 'available',
                digest: 'digest-teardown',
                actions: [EXPLAIN_ACTION],
                enabled: true,
                binding: `binding-teardown-${loadCount}`,
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                stateScope: 'shared',
                state: { items: loadCount },
                stateRevision: loadCount,
              })
            );
          }
          if (url.endsWith('/app/requests') && method === 'POST') {
            return Promise.resolve(
              makeJsonResponse(
                {
                  id: 'req-teardown-1',
                  seq: 1,
                  action: EXPLAIN_ACTION.name,
                  state: 'completed',
                  revision: 2,
                  deadline: new Date(Date.now() + 60_000).toISOString(),
                },
                200
              )
            );
          }
          return Promise.resolve(makeJsonResponse({}, 404));
        })
      );

      const docRemoveSpy = vi.spyOn(document, 'removeEventListener');
      const winRemoveSpy = vi.spyOn(window, 'removeEventListener');

      const mountP = mountReadyController({ viewerId: 'user-ada', artifactId: 'art-1', seq: 1 });
      await flushPort();
      await vi.advanceTimersByTimeAsync(25);
      const h = await mountP;
      h.ctrl.openPanel();
      h.ctrl.setAutoConfirm(true);
      h.ctrl.closePanel();

      // Complete an action so the 4s transient Done timer is active alongside bindingExpiryTimer.
      h.propose('corr-teardown-1');
      await flushPort();
      expect(h.getSnap().completedFeedbackVisible).toBe(true);
      expect(vi.getTimerCount()).toBeGreaterThanOrEqual(2);

      // destroy() (via invalidate()) must clear both the transient Done timer and ResumeRefresh listeners.
      h.ctrl.destroy();
      expect(vi.getTimerCount()).toBe(0);
      expect(docRemoveSpy).toHaveBeenCalledWith('visibilitychange', expect.any(Function));
      expect(winRemoveSpy).toHaveBeenCalledWith('pageshow', expect.any(Function));

      // Dispatching foreground return events after destroy() must not trigger /app/load.
      const loadsAfterDestroy = loadCount;
      const visSpy = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
      document.dispatchEvent(new Event('visibilitychange'));
      visSpy.mockReturnValue('visible');
      document.dispatchEvent(new Event('visibilitychange'));
      const pageShow = new Event('pageshow') as PageTransitionEvent;
      Object.defineProperty(pageShow, 'persisted', { value: true });
      window.dispatchEvent(pageShow);
      await vi.advanceTimersByTimeAsync(TRANSIENT_SUCCESS_FEEDBACK_MS * 2);
      expect(loadCount).toBe(loadsAfterDestroy);

      visSpy.mockRestore();
      docRemoveSpy.mockRestore();
      winRemoveSpy.mockRestore();
    } finally {
      vi.useRealTimers();
    }
  });
});

describe('Per-action confirmation policy (ptone/scion#13228)', () => {
  const origFetch = globalThis.fetch;

  const MAKE_MOVE_ACTION: AppActionContract = {
    name: 'make_move',
    label: 'Play cell',
    mode: 'typed',
    confirmation: 'none',
    input: {
      cell: { kind: 'integer', type: 'integer', minimum: 0, maximum: 8 },
    },
    output: {
      ok: { kind: 'boolean', type: 'boolean' },
    },
  };

  const NEW_GAME_ACTION: AppActionContract = {
    name: 'new_game',
    label: 'New game',
    mode: 'typed',
    input: {},
    output: {
      ok: { kind: 'boolean', type: 'boolean' },
    },
  };

  const RESET_SCORES_ACTION: AppActionContract = {
    name: 'reset_scores',
    label: 'Reset board & scores',
    mode: 'typed',
    confirmation: 'always',
    input: {},
    output: {
      ok: { kind: 'boolean', type: 'boolean' },
    },
  };

  const TTT_ACTIONS: AppActionContract[] = [MAKE_MOVE_ACTION, NEW_GAME_ACTION, RESET_SCORES_ACTION];

  beforeEach(() => {
    clearAllAutoConfirmStorage();
    window.__SCION_FEATURES__ = {};
    resetServerFlagStateForTests();
  });

  afterEach(() => {
    clearAllAutoConfirmStorage();
    globalThis.fetch = origFetch;
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  it('normalizes confirmation fail-closed via resolveActionConfirmation', () => {
    expect(resolveActionConfirmation(undefined)).toBe('default');
    expect(resolveActionConfirmation(null)).toBe('default');
    expect(resolveActionConfirmation({})).toBe('default');
    expect(resolveActionConfirmation({ confirmation: undefined })).toBe('default');
    expect(
      resolveActionConfirmation({
        confirmation: '' as unknown as AppActionContract['confirmation'],
      })
    ).toBe('default');
    expect(resolveActionConfirmation({ confirmation: 'default' })).toBe('default');
    expect(resolveActionConfirmation({ confirmation: 'none' })).toBe('none');
    expect(resolveActionConfirmation({ confirmation: 'always' })).toBe('always');
    // Unrecognized non-empty values fail closed to 'always'
    for (const bad of ['never', 'NONE', 'prompt', 'optional', null, 123, false]) {
      expect(
        resolveActionConfirmation({
          confirmation: bad as unknown as AppActionContract['confirmation'],
        })
      ).toBe('always');
    }
  });

  async function mountStatefulTTT(opts?: {
    actions?: AppActionContract[];
    requestStatus?: number;
    requestErrorCode?: string;
    holdWait?: boolean;
  }) {
    let postCount = 0;
    let stateRev = 1;
    let boardState = '_________';
    let releaseWait: (() => void) | null = null;
    const postedActions: Array<{ action: string; input: Record<string, unknown> }> = [];
    const loadCapabilities: string[][] = [];
    const actions = opts?.actions ?? TTT_ACTIONS;

    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.endsWith('/app/load')) {
        const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
          capabilities?: string[];
        };
        loadCapabilities.push(Array.isArray(body.capabilities) ? body.capabilities : []);
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            ownerDisplayName: 'Game Agent',
            ownerAvailability: 'available',
            digest: 'sha256-ttt-v1',
            actions,
            enabled: true,
            binding: 'ab1.ttt.binding',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
            stateScope: 'shared',
            state: { board: boardState },
            stateRevision: stateRev,
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        postCount += 1;
        const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
          action: string;
          input: Record<string, unknown>;
        };
        postedActions.push({ action: body.action, input: body.input });
        if (opts?.requestStatus && opts.requestStatus >= 400) {
          return Promise.resolve(
            makeJsonResponse(
              { error: { code: opts.requestErrorCode ?? 'request_failed', message: 'err' } },
              opts.requestStatus
            )
          );
        }
        return Promise.resolve(
          makeJsonResponse(
            {
              id: `ttt-req-${postCount}`,
              seq: 1,
              state: 'queued',
              revision: 1,
              deadline: new Date(Date.now() + 300_000).toISOString(),
            },
            202
          )
        );
      }
      if (url.includes('/wait')) {
        const respondCompleted = () => {
          stateRev += 1;
          boardState = `____X____`;
          return makeJsonResponse({
            id: `ttt-req-${postCount}`,
            seq: 1,
            action: postedActions[postedActions.length - 1]?.action ?? 'make_move',
            state: 'completed',
            revision: 2,
            createdAt: new Date().toISOString(),
            deadline: new Date(Date.now() + 300_000).toISOString(),
            completedAt: new Date().toISOString(),
            result: { ok: true },
          });
        };
        if (opts?.holdWait) {
          return new Promise<Response>((resolve) => {
            releaseWait = () => resolve(respondCompleted());
          });
        }
        return Promise.resolve(respondCompleted());
      }
      return Promise.resolve(makeJsonResponse({ error: 'unexpected' }, 404));
    });
    globalThis.fetch = fetchMock as unknown as typeof fetch;

    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      snap = s;
    });
    const mock = makeMockIframe();
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-ttt',
      seq: 1,
      isCurrentVersion: true,
      viewerId: 'user-ada',
      allowedFiles: ['index.html'],
    });
    const framePort = mock.getPort();
    const { mountId, generation } = mock.getBoot();
    const frameMessages: Record<string, unknown>[] = [];
    framePort.onmessage = (e: MessageEvent) => {
      frameMessages.push(e.data as Record<string, unknown>);
    };
    framePort.start();
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type: 'ready',
      correlationId: 'frame:ready',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flush();

    const propose = (
      correlationId: string,
      action: string,
      input: Record<string, unknown> = {}
    ) => {
      framePort.postMessage({
        protocol: APP_BRIDGE_PROTOCOL,
        mountId,
        generation,
        type: 'propose',
        correlationId,
        payload: { action, input },
      });
    };

    return {
      ctrl,
      framePort,
      mountId,
      generation,
      frameMessages,
      propose,
      getSnap: () => snap!,
      getPostCount: () => postCount,
      getPostedActions: () => postedActions,
      getLoadCapabilities: () => loadCapabilities,
      releaseWait: () => releaseWait?.(),
    };
  }

  it('executes confirmation: "none" immediately on fresh open while keeping panel collapsed and pushing refreshed state', async () => {
    const h = await mountStatefulTTT();
    expect(h.getLoadCapabilities()[0]).toContain(APP_LOAD_CAPABILITY_ACTION_CONFIRMATION);
    expect(h.getSnap().autoConfirm).toBe(false);
    expect(h.getSnap().panelOpen).toBe(false);

    // First click on make_move dispatches immediately with 0 dialogs.
    h.propose('move-1', 'make_move', { cell: 4 });
    await flush();

    expect(h.getPostCount()).toBe(1);
    expect(h.getPostedActions()[0]).toEqual({ action: 'make_move', input: { cell: 4 } });
    expect(h.getSnap().pendingProposal).toBeNull();
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().activeRequest?.state).toBe('completed');
    expect(
      h.frameMessages.some((m) => m.type === 'completed' && m.correlationId === 'move-1')
    ).toBe(true);
    // Refreshed state (revision 2) pushed to iframe.
    expect(
      h.frameMessages.some(
        (m) => m.type === 'state' && (m.payload as Record<string, unknown>).revision === 2
      )
    ).toBe(true);

    h.ctrl.destroy();
  });

  it('keeps polling confirmation: "none" when closePanel() is called while in-flight', async () => {
    const h = await mountStatefulTTT({ holdWait: true });
    h.ctrl.openPanel();
    expect(h.getSnap().panelOpen).toBe(true);

    h.propose('move-inflight', 'make_move', { cell: 4 });
    await flush();
    expect(h.getPostCount()).toBe(1);
    expect(h.getSnap().polling).toBe(true);

    // Closing the panel while the prompt-free request is in-flight keeps polling alive.
    h.ctrl.closePanel();
    expect(h.getSnap().panelOpen).toBe(false);
    expect(h.getSnap().polling).toBe(true);

    h.releaseWait();
    await flush();
    expect(h.getSnap().activeRequest?.state).toBe('completed');
    expect(
      h.frameMessages.some((m) => m.type === 'completed' && m.correlationId === 'move-inflight')
    ).toBe(true);
    expect(
      h.frameMessages.some(
        (m) => m.type === 'state' && (m.payload as Record<string, unknown>).revision === 2
      )
    ).toBe(true);

    h.ctrl.destroy();
  });

  it('keeps armed Review pick isolated (1 selection, 0 proposals) and declines separately injected proposals with review_active (hr-arch regression)', async () => {
    const h = await mountStatefulTTT();
    expect(h.getSnap().autoConfirm).toBe(false);

    // 1. Normal armed B2 pick: review bridge captures selection; 0 proposals, 0 POSTs, 0 pending mark.
    const reviewSelections: unknown[] = [];
    h.ctrl.setReviewBridge(
      {
        handleSharedMessage: (e: MessageEvent) => {
          reviewSelections.push(e.data);
        },
        attachSharedPort: vi.fn(),
        setTheme: vi.fn(),
        detach: vi.fn(),
      } as unknown as Parameters<ArtifactAppController['setReviewBridge']>[0],
      true
    );
    h.ctrl.setReviewGestureBlocking(true, 'review_arm');
    h.framePort.postMessage({
      protocol: 'scion.review.v1',
      type: 'pick',
      payload: { selector: '[data-cell="4"]', label: 'B2' },
    });
    await flush();
    expect(reviewSelections).toHaveLength(1);
    expect(h.getPostCount()).toBe(0);
    expect(h.getSnap().pendingProposal).toBeNull();
    expect(h.frameMessages.filter((m) => m.type === 'accepted' || m.type === 'declined')).toEqual(
      []
    );

    // 2. Separately injected propose while armed -> declined with review_active, 0 POSTs, 0 pending mark.
    h.propose('review-move', 'make_move', { cell: 4 });
    await flush();

    expect(h.getPostCount()).toBe(0);
    expect(h.getSnap().pendingProposal).toBeNull();
    expect(
      h.frameMessages.some(
        (m) =>
          m.type === 'declined' &&
          m.correlationId === 'review-move' &&
          (m.payload as Record<string, unknown>).reason === 'review_active'
      )
    ).toBe(true);

    // 3. After dismissal -> 0 replayed requests, then 1 fresh prompt-free move succeeds.
    h.ctrl.setReviewGestureBlocking(false);
    await flush();
    expect(h.getPostCount()).toBe(0);

    h.propose('play-move', 'make_move', { cell: 4 });
    await flush();
    expect(h.getPostCount()).toBe(1);
    expect(
      h.frameMessages.some((m) => m.type === 'completed' && m.correlationId === 'play-move')
    ).toBe(true);

    h.ctrl.destroy();
  });

  it('forces confirmation dialog for confirmation: "always" even when Confirm: Off, without resetting autoConfirm for default actions', async () => {
    const h = await mountStatefulTTT();
    h.ctrl.openPanel();
    h.ctrl.setAutoConfirm(true);
    expect(h.getSnap().autoConfirm).toBe(true);

    // Propose reset_scores (confirmation: "always") -> opens dialog, 0 POSTs.
    h.propose('reset-1', 'reset_scores', {});
    await flush();
    expect(h.getPostCount()).toBe(0);
    expect(h.getSnap().pendingProposal?.action.name).toBe('reset_scores');
    expect(h.getSnap().autoConfirm).toBe(true);

    // Cancel -> declined with user_declined, 0 POSTs.
    h.ctrl.cancelPendingProposal('user_declined');
    await flush();
    expect(h.getPostCount()).toBe(0);
    expect(
      h.frameMessages.some(
        (m) =>
          m.type === 'declined' &&
          m.correlationId === 'reset-1' &&
          (m.payload as Record<string, unknown>).reason === 'user_declined'
      )
    ).toBe(true);

    // Re-propose and confirm -> submits once.
    h.propose('reset-2', 'reset_scores', {});
    await flush();
    await h.ctrl.confirmProposal();
    await flush();
    expect(h.getPostCount()).toBe(1);
    expect(h.getPostedActions()[0].action).toBe('reset_scores');
    expect(h.getSnap().autoConfirm).toBe(true);

    // Default action (new_game) still executes prompt-free under Confirm: Off.
    h.propose('new-game-1', 'new_game', {});
    await flush();
    expect(h.getPostCount()).toBe(2);
    expect(h.getPostedActions()[1].action).toBe('new_game');

    h.ctrl.destroy();
  });

  it('drops untrusted iframe propose payload attempting to spoof confirmation: "none"', async () => {
    const h = await mountStatefulTTT();
    h.framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: h.mountId,
      generation: h.generation,
      type: 'propose',
      correlationId: 'spoof-1',
      payload: { action: 'reset_scores', input: {}, confirmation: 'none' },
    });
    await flush();

    expect(h.getPostCount()).toBe(0);
    expect(h.getSnap().pendingProposal).toBeNull();
    expect(h.frameMessages.some((m) => m.correlationId === 'spoof-1')).toBe(false);

    h.ctrl.destroy();
  });

  it('rate-limits confirmation: "none" after 10/60s without prompting or auto-replaying, and resumes after cooldown', async () => {
    let fakeNow = Date.now();
    const nowSpy = vi.spyOn(Date, 'now').mockImplementation(() => fakeNow);

    const h = await mountStatefulTTT();
    expect(h.getSnap().autoConfirm).toBe(false);

    for (let i = 1; i <= AUTO_CONFIRM_BURST_LIMIT; i += 1) {
      h.propose(`none-burst-${i}`, 'make_move', { cell: i % 9 });
      await flush();
    }
    expect(h.getPostCount()).toBe(AUTO_CONFIRM_BURST_LIMIT);
    expect(h.getSnap().pendingProposal).toBeNull();

    // 11th rapid confirmation: "none" does NOT open a confirmation prompt;
    // it declines with rate_limited and surfaces a visible cooldown error.
    h.propose('none-burst-11', 'make_move', { cell: 0 });
    await flush();
    expect(h.getPostCount()).toBe(AUTO_CONFIRM_BURST_LIMIT);
    expect(h.getSnap().pendingProposal).toBeNull();
    expect(h.getSnap().statusError).toBe(PROMPT_FREE_RATE_LIMIT_MESSAGE);
    expect(
      h.frameMessages.some(
        (m) =>
          m.type === 'declined' &&
          m.correlationId === 'none-burst-11' &&
          (m.payload as Record<string, unknown>).reason === 'rate_limited'
      )
    ).toBe(true);

    // Advancing past the 60s window does NOT auto-replay the declined 11th move.
    fakeNow += AUTO_CONFIRM_BURST_WINDOW_MS + 1000;
    await flush();
    expect(h.getPostCount()).toBe(AUTO_CONFIRM_BURST_LIMIT);

    // A fresh move after cooldown runs prompt-free again and clears statusError.
    h.propose('none-burst-12', 'make_move', { cell: 1 });
    await flush();
    expect(h.getPostCount()).toBe(AUTO_CONFIRM_BURST_LIMIT + 1);
    expect(h.getSnap().pendingProposal).toBeNull();
    expect(h.getSnap().statusError).toBe('');

    nowSpy.mockRestore();
    h.ctrl.destroy();
  });

  it('falls back to confirmation dialog for confirmation: "none" when tab is backgrounded', async () => {
    const h = await mountStatefulTTT();
    const visSpy = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');

    h.propose('hidden-move', 'make_move', { cell: 4 });
    await flush();

    expect(h.getPostCount()).toBe(0);
    expect(h.getSnap().pendingProposal?.correlationId).toBe('hidden-move');

    visSpy.mockRestore();
    h.ctrl.destroy();
  });

  it('surfaces manual Retry dialog on 503 agent_temporarily_unavailable for confirmation: "none" without auto-retry', async () => {
    const h = await mountStatefulTTT({
      requestStatus: 503,
      requestErrorCode: 'agent_temporarily_unavailable',
    });

    h.propose('retry-move', 'make_move', { cell: 4 });
    await flush();

    expect(h.getPostCount()).toBe(1);
    expect(h.getSnap().pendingProposal?.correlationId).toBe('retry-move');
    expect(h.getSnap().unavailableRetry).toBe(true);

    h.ctrl.destroy();
  });

  it('updates Confirm: Off notice banner copy in <scion-app-panel> when any action declares confirmation: "always"', async () => {
    const panel = document.createElement('scion-app-panel') as ScionAppPanel;
    panel.artifactId = 'art-ttt';
    panel.viewedSeq = 3;
    panel.isCurrentVersion = true;
    panel.appEnabled = true;
    panel.autoConfirm = true;
    panel.ownerDisplayName = 'Game Agent';
    panel.actions = TTT_ACTIONS;
    document.body.appendChild(panel);
    await panel.updateComplete;

    const notice = panel.shadowRoot?.querySelector('[data-app-autoconfirm-notice]');
    expect(notice?.textContent).toContain('Standard actions are sent to Game Agent without asking');
    expect(notice?.textContent).toContain('actions marked always-confirm still ask');

    // Without any always-confirm action, preserves the original banner copy.
    panel.actions = [MAKE_MOVE_ACTION, NEW_GAME_ACTION];
    await panel.updateComplete;
    const noticeDefault = panel.shadowRoot?.querySelector('[data-app-autoconfirm-notice]');
    expect(noticeDefault?.textContent).toContain(
      'Actions from this app are sent to Game Agent without asking.'
    );
    expect(noticeDefault?.textContent).not.toContain('always-confirm');
  });
});
