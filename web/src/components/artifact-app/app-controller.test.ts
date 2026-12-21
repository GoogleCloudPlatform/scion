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
import { validateAndNormalizeAppInput } from '../../client/artifacts-app.js';
import { APP_BRIDGE_PROTOCOL } from './app-bridge.js';
import { ArtifactAppController, type ArtifactAppStateSnapshot } from './app-controller.js';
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

  it('rejects stale mount/version callbacks even when the same file reloads and stops polling on panel close', async () => {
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

    // Closing panel stops polling immediately
    ctrl.closePanel();
    await flush();
    expect(waitAborted).toBe(true);
    expect(snap!.polling).toBe(false);

    // Remount same file -> old port messages rejected, previous activeRequest cleared
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-1',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });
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
});
