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
  APP_BOOTSTRAP_TYPE,
  APP_BRIDGE_PROTOCOL,
  APP_READY_TIMEOUT_MS,
  ArtifactAppBridge,
  MAX_APP_MESSAGE_BYTES,
  type AppProposalEvent,
  type AppReadyEvent,
} from './app-bridge.js';
import { HTML_REVIEW_PROTOCOL, HTMLReviewBridge } from '../artifact-review/html-review-bridge.js';

interface MockIframeHarness {
  iframe: HTMLIFrameElement;
  postMessage: ReturnType<typeof vi.fn>;
  getTransferredPort: () => MessagePort;
  getBootstrapMessage: () => Record<string, unknown>;
}

function makeMockIframe(): MockIframeHarness {
  const postMessage = vi.fn();
  const iframe = {
    contentWindow: { postMessage },
  } as unknown as HTMLIFrameElement;
  return {
    iframe,
    postMessage,
    getTransferredPort: () => {
      const call = postMessage.mock.calls[postMessage.mock.calls.length - 1];
      const transfer = call?.[2] as Transferable[] | undefined;
      return transfer?.[0] as MessagePort;
    },
    getBootstrapMessage: () => {
      const call = postMessage.mock.calls[postMessage.mock.calls.length - 1];
      return (call?.[0] ?? {}) as Record<string, unknown>;
    },
  };
}

function flushPort(): Promise<void> {
  return new Promise((r) => setTimeout(r, 15));
}

describe('ArtifactAppBridge (scion.app.v1)', () => {
  beforeEach(() => {
    vi.useRealTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('negotiates one port per document via scion.app.v1:bootstrap transferred only to contentWindow', async () => {
    const readyEvents: AppReadyEvent[] = [];
    const proposals: AppProposalEvent[] = [];
    const bridge = new ArtifactAppBridge({
      onReady: (ev) => readyEvents.push(ev),
      onPropose: (ev) => proposals.push(ev),
    });
    bridge.setAllowedFiles(['index.html']);

    const mock = makeMockIframe();
    const mountId = bridge.attach(mock.iframe, {
      themeChoice: 'light',
      offeredChannels: ['app', 'review'],
    });
    expect(mountId).toBeTruthy();
    expect(mock.postMessage).toHaveBeenCalledTimes(1);

    const boot = mock.getBootstrapMessage();
    expect(boot.type).toBe(APP_BOOTSTRAP_TYPE);
    expect(boot.mountId).toBe(mountId);
    expect(boot.generation).toBe(1);
    expect(boot.theme).toBe('light');
    expect(boot.channels).toEqual(['app', 'review']);

    const framePort = mock.getTransferredPort();
    expect(framePort).toBeDefined();

    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation: 1,
      type: 'ready',
      correlationId: 'frame:ready',
      payload: { channels: ['app', 'review'], file: 'index.html' },
    });
    await flushPort();

    expect(readyEvents).toHaveLength(1);
    expect(readyEvents[0]).toMatchObject({
      mountId,
      generation: 1,
      file: 'index.html',
      appSupported: true,
      reviewSupported: true,
    });
    expect(bridge.isAppChannelActive).toBe(true);

    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation: 1,
      type: 'propose',
      correlationId: 'req-1',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' } },
    });
    await flushPort();

    expect(proposals).toHaveLength(1);
    expect(proposals[0]).toEqual({
      mountId,
      generation: 1,
      correlationId: 'req-1',
      action: 'explainVariance',
      input: { quarter: 'Q4' },
    });

    bridge.destroy();
  });

  it('disables actions when frame ready does not arrive within 5 seconds', () => {
    vi.useFakeTimers();
    const timeouts: Array<{ mountId: string; gen: number }> = [];
    const bridge = new ArtifactAppBridge({
      onReadyTimeout: (mountId, gen) => timeouts.push({ mountId, gen }),
    });
    const mock = makeMockIframe();
    const mountId = bridge.attach(mock.iframe, { offeredChannels: ['app'] });

    expect(bridge.isReady).toBe(false);
    expect(bridge.isReadyTimedOut).toBe(false);

    vi.advanceTimersByTime(APP_READY_TIMEOUT_MS - 1);
    expect(timeouts).toHaveLength(0);

    vi.advanceTimersByTime(1);
    expect(timeouts).toEqual([{ mountId, gen: 1 }]);
    expect(bridge.isReadyTimedOut).toBe(true);
    expect(bridge.isAppChannelActive).toBe(false);

    bridge.destroy();
  });

  it('rejects unexpected keys, wrong direction/generation, unknown capability, invalid data, and >32 KiB envelopes', async () => {
    const readyEvents: AppReadyEvent[] = [];
    const proposals: AppProposalEvent[] = [];
    const bridge = new ArtifactAppBridge({
      onReady: (ev) => readyEvents.push(ev),
      onPropose: (ev) => proposals.push(ev),
    });
    const mock = makeMockIframe();
    const mountId = bridge.attach(mock.iframe, { offeredChannels: ['app'] });
    const framePort = mock.getTransferredPort();

    // Reject unknown capability in ready (review was NOT offered)
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation: 1,
      type: 'ready',
      correlationId: 'r1',
      payload: { channels: ['app', 'review'], file: 'index.html' },
    });
    // Reject extra top-level key
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation: 1,
      type: 'ready',
      correlationId: 'r2',
      payload: { channels: ['app'], file: 'index.html' },
      extraKey: true,
    });
    // Reject wrong generation
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation: 99,
      type: 'ready',
      correlationId: 'r3',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flushPort();
    expect(readyEvents).toHaveLength(0);

    // Now send valid ready
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation: 1,
      type: 'ready',
      correlationId: 'r-ok',
      payload: { channels: ['app'], file: 'index.html' },
    });
    await flushPort();
    expect(readyEvents).toHaveLength(1);

    // Reject wrong direction (shell-only message sent from frame)
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation: 1,
      type: 'accepted',
      correlationId: 'c1',
      payload: {},
    });
    // Reject extra payload key in propose
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation: 1,
      type: 'propose',
      correlationId: 'c2',
      payload: { action: 'explainVariance', input: { quarter: 'Q4' }, binding: 'spoof' },
    });
    // Reject oversized > 32 KiB envelope
    framePort.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation: 1,
      type: 'propose',
      correlationId: 'c3',
      payload: { action: 'explainVariance', input: { big: 'x'.repeat(MAX_APP_MESSAGE_BYTES) } },
    });
    await flushPort();
    expect(proposals).toHaveLength(0);

    bridge.destroy();
  });

  it('preserves flat scion.review.v1 unchanged on review-only sites and multiplexes only when review is enabled', async () => {
    // 1. Review-only site: unchanged scion.review.v1:bootstrap and flat envelope
    const reviewOnlyMock = makeMockIframe();
    const standaloneSelections: string[] = [];
    const reviewOnly = new HTMLReviewBridge({
      onSelection: (sel) => standaloneSelections.push(sel.tag),
    });
    reviewOnly.attach(reviewOnlyMock.iframe, 'light');
    const reviewBoot = reviewOnlyMock.getBootstrapMessage();
    expect(reviewBoot.type).toBe(`${HTML_REVIEW_PROTOCOL}:bootstrap`);
    expect('channels' in reviewBoot).toBe(false);
    expect('correlationId' in reviewBoot).toBe(false);

    const reviewPort = reviewOnlyMock.getTransferredPort();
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
    await flushPort();
    expect(standaloneSelections).toEqual(['variance-q4']);
    reviewOnly.destroy();

    // 2. App site: flat scion.review.v1 multiplexed ONLY when review is enabled
    const multiplexedSelections: string[] = [];
    const reviewBridge = new HTMLReviewBridge({
      onSelection: (sel) => multiplexedSelections.push(sel.tag),
    });
    const appBridge = new ArtifactAppBridge({});
    const appMock = makeMockIframe();
    const mountId = appBridge.attach(appMock.iframe, {
      offeredChannels: ['app', 'review'],
    });
    const framePort = appMock.getTransferredPort();

    // Review initially disabled -> flat scion.review.v1 message ignored
    framePort.postMessage({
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
    await flushPort();
    expect(multiplexedSelections).toEqual([]);

    // Enable review on shared port -> flat scion.review.v1 parsed without channel/correlationId
    appBridge.setReviewBridge(reviewBridge, true);
    framePort.postMessage({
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
    await flushPort();
    expect(multiplexedSelections).toEqual(['variance-q4']);

    // Destroying reviewBridge detaches review without closing the shared app port
    const frameReceived: Record<string, unknown>[] = [];
    framePort.onmessage = (e: MessageEvent) => {
      frameReceived.push(e.data as Record<string, unknown>);
    };
    framePort.start();
    reviewBridge.destroy();
    appBridge.setReviewBridge(null, false);
    appBridge.sendCompleted('req-after-review-close');
    await flushPort();

    expect(
      frameReceived.some(
        (m) =>
          m.protocol === APP_BRIDGE_PROTOCOL &&
          m.type === 'completed' &&
          m.correlationId === 'req-after-review-close'
      )
    ).toBe(true);

    appBridge.destroy();
  });

  it('ships valid Phase 1 interactive-app demo fixture matching program §4', () => {
    const fixtureDir = resolve(process.cwd(), '../pkg/artifacts/testdata/interactive-app');
    const manifest = JSON.parse(readFileSync(resolve(fixtureDir, 'scion-app.json'), 'utf8')) as {
      schemaVersion: number;
      entry: string;
      actions: Array<{
        name: string;
        label: string;
        mode: string;
        input: { quarter: { enum: string[] } };
        output: { explanation: { type: string; maxLength: number } };
      }>;
    };
    expect(manifest).toEqual({
      schemaVersion: 1,
      entry: 'index.html',
      actions: [
        {
          name: 'explainVariance',
          label: 'Explain variance',
          mode: 'typed',
          input: { quarter: { enum: ['Q1', 'Q2', 'Q3', 'Q4'] } },
          output: { explanation: { type: 'string', maxLength: 2000 } },
        },
      ],
    });

    const reviewIndex = JSON.parse(
      readFileSync(resolve(fixtureDir, 'scion-review.json'), 'utf8')
    ) as { schemaVersion: number; targets: Array<{ tag: string; file: string; label: string }> };
    expect(reviewIndex.targets).toContainEqual({
      tag: 'variance-q4',
      file: 'index.html',
      label: 'Explain variance',
    });

    const indexHtml = readFileSync(resolve(fixtureDir, 'index.html'), 'utf8');
    expect(indexHtml).toContain('120');
    expect(indexHtml).toContain('100');
    expect(indexHtml).toContain('seats');
    expect(indexHtml).toContain('data-review-id="variance-q4"');
    expect(indexHtml).toContain('explainVariance');

    const helperJs = readFileSync(resolve(fixtureDir, 'scion-app-helper.js'), 'utf8');
    expect(helperJs).toContain('scion.app.v1:bootstrap');
    expect(helperJs).toContain('scion.review.v1');
    expect(helperJs).toContain('scion:app-ready');
    expect(helperJs).toContain('getState');
    expect(helperJs).toContain('onState');
  });

  it('scion-app-helper.js notifies onReady callbacks (including late subscribers), supports unsubscribe, and dispatches scion:app-ready', async () => {
    const fixtureDir = resolve(process.cwd(), '../pkg/artifacts/testdata/interactive-app');
    const helperJs = readFileSync(resolve(fixtureDir, 'scion-app-helper.js'), 'utf8');

    const prevScionApp = (window as unknown as Record<string, unknown>).scionApp;
    const channel = new MessageChannel();
    const portMessages: unknown[] = [];
    channel.port1.onmessage = (e: MessageEvent) => {
      portMessages.push(e.data);
    };
    channel.port1.start();

    const readyEvents: Array<{ detail: { channels: string[]; file: string }; wasReady: boolean }> =
      [];
    const onDomReady = (ev: Event): void => {
      const ce = ev as CustomEvent<{ channels: string[]; file: string }>;
      const api = (window as unknown as { scionApp?: { isReady: () => boolean } }).scionApp;
      readyEvents.push({ detail: ce.detail, wasReady: Boolean(api?.isReady()) });
    };
    window.addEventListener('scion:app-ready', onDomReady);

    try {
      // Load the classic helper script in the test window.
      // eslint-disable-next-line @typescript-eslint/no-implied-eval
      new Function(helperJs)();

      const api = (
        window as unknown as {
          scionApp: {
            isReady: () => boolean;
            onReady: (fn: (detail: { channels: string[]; file: string }) => void) => () => void;
            propose: (action: string, input?: Record<string, unknown>) => Promise<unknown>;
          };
        }
      ).scionApp;

      expect(api.isReady()).toBe(false);

      const cbCalls: Array<{ detail: { channels: string[]; file: string }; wasReady: boolean }> =
        [];
      const unsubCalls: unknown[] = [];

      // Listener that throws must not block other listeners or the DOM event.
      api.onReady(() => {
        throw new Error('listener boom');
      });
      api.onReady((detail) => {
        cbCalls.push({ detail, wasReady: api.isReady() });
      });
      const unsub = api.onReady((detail) => {
        unsubCalls.push(detail);
      });
      unsub();

      // Simulate parent Shell bootstrap handshake.
      window.dispatchEvent(
        new MessageEvent('message', {
          data: {
            type: APP_BOOTSTRAP_TYPE,
            mountId: 'mount-helper-test',
            generation: 1,
            theme: 'light',
            tokens: { '--scion-surface': '#ffffff' },
            channels: ['app', 'review'],
          },
          ports: [channel.port2],
        })
      );
      await flushPort();

      expect(api.isReady()).toBe(true);
      expect(cbCalls).toHaveLength(1);
      expect(cbCalls[0].wasReady).toBe(true);
      expect(cbCalls[0].detail.channels).toEqual(['app', 'review']);
      expect(unsubCalls).toHaveLength(0);

      expect(readyEvents).toHaveLength(1);
      expect(readyEvents[0].wasReady).toBe(true);
      expect(readyEvents[0].detail.channels).toEqual(['app', 'review']);

      // Late subscriber fires immediately with ready detail.
      const lateCalls: Array<{ channels: string[]; file: string }> = [];
      api.onReady((detail) => {
        lateCalls.push(detail);
      });
      expect(lateCalls).toHaveLength(1);
      expect(lateCalls[0].channels).toEqual(['app', 'review']);

      // Zero-input propose omits input and sends {}.
      void api.propose('get_state');
      await flushPort();
      const proposeMsg = portMessages.find((m) => (m as { type?: string }).type === 'propose') as
        | { payload?: { action?: string; input?: Record<string, unknown> } }
        | undefined;
      expect(proposeMsg?.payload).toEqual({ action: 'get_state', input: {} });
    } finally {
      window.removeEventListener('scion:app-ready', onDomReady);
      channel.port1.close();
      channel.port2.close();
      if (prevScionApp === undefined) {
        delete (window as unknown as Record<string, unknown>).scionApp;
      } else {
        (window as unknown as Record<string, unknown>).scionApp = prevScionApp;
      }
    }
  });

  it('sends strict 6-key state messages over the negotiated MessagePort', async () => {
    const received: unknown[] = [];
    let framePort: MessagePort | null = null;
    const iframe = {
      contentWindow: {
        postMessage(_data: unknown, _targetOrigin: string, transfer?: Transferable[]) {
          framePort = (transfer?.[0] as MessagePort) ?? null;
          if (framePort) {
            framePort.onmessage = (ev: MessageEvent) => received.push(ev.data);
            framePort.start();
          }
        },
      },
    } as unknown as HTMLIFrameElement;

    const bridge = new ArtifactAppBridge({});
    const mountId = bridge.attach(iframe);
    expect(mountId).toBeTruthy();

    bridge.sendState(3, { done: true, title: 'Ship Wave 2', count: 1 });
    await new Promise((r) => setTimeout(r, 10));

    expect(received).toHaveLength(1);
    const msg = received[0] as Record<string, unknown>;
    expect(Object.keys(msg).sort()).toEqual([
      'correlationId',
      'generation',
      'mountId',
      'payload',
      'protocol',
      'type',
    ]);
    expect(msg.protocol).toBe(APP_BRIDGE_PROTOCOL);
    expect(msg.mountId).toBe(mountId);
    expect(msg.generation).toBe(1);
    expect(msg.type).toBe('state');
    expect(msg.correlationId).toBe('shell:state');
    expect(msg.payload).toEqual({
      revision: 3,
      state: { done: true, title: 'Ship Wave 2', count: 1 },
    });

    bridge.destroy();
  });
});
