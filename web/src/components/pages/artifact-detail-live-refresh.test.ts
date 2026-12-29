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
 * Tests for artifact live version detection, visibility-gated SSE lifecycle,
 * Live toggle persistence, coalescing-to-latest, 300ms settle deferral,
 * interactive-app deferral guards, and SEC-12472-2 autoConfirm reset on
 * reload (ptone/scion#12794).
 */

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ArtifactResponse } from '../../client/artifacts.js';
import type { ArtifactAppStateSnapshot } from '../artifact-app/app-controller.js';
import {
  ARTIFACTS_APPS_FLAG,
  ARTIFACTS_LIVE_REFRESH_FLAG,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import { ACCOUNT_TEARDOWN_EVENT } from '../../utils/auth.js';
import type { ScionPageArtifactDetail } from './artifact-detail.js';

const ID = 'art-live-1';
const ID_OTHER = 'art-live-2';

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  readonly url: string;
  readonly init: EventSourceInit | undefined;
  closed = false;
  onerror: (() => void) | null = null;
  private listeners = new Map<string, Array<(e: Event) => void>>();

  constructor(url: string, init?: EventSourceInit) {
    this.url = url;
    this.init = init;
    FakeEventSource.instances.push(this);
  }

  addEventListener(type: string, fn: (e: Event) => void): void {
    const list = this.listeners.get(type) ?? [];
    list.push(fn);
    this.listeners.set(type, list);
  }

  emit(type: string, payload: Record<string, unknown>): void {
    const ev = new MessageEvent(type, { data: JSON.stringify(payload) });
    for (const fn of this.listeners.get(type) ?? []) {
      fn(ev);
    }
  }

  triggerError(): void {
    this.onerror?.();
  }

  close(): void {
    this.closed = true;
  }
}

function makeTextArtifact(opts: {
  id?: string;
  seq: number;
  currentSeq?: number;
  scopeKind?: string;
  body?: string;
}): ArtifactResponse {
  const id = opts.id ?? ID;
  const currentSeq = opts.currentSeq ?? opts.seq;
  return {
    artifact: {
      id,
      ref: `scion://artifact/${id}`,
      scopeKind: opts.scopeKind ?? 'project',
      scopeRef: 'proj-1',
      ownerKind: 'agent',
      ownerRef: 'agent-1',
      title: 'Live Report',
      currentSeq,
      createdAt: '2026-04-01T00:00:00Z',
      updatedAt: '2026-04-01T00:00:00Z',
    },
    version: {
      seq: opts.seq,
      ref: `scion://artifact/${id}@${opts.seq}`,
      kind: 'publish',
      entryPath: 'report.md',
      totalBytes: (opts.body ?? `version ${opts.seq}`).length,
      fileCount: 1,
      createdAt: '2026-04-01T00:00:00Z',
      state: 'ready',
      files: [
        {
          path: 'report.md',
          size: (opts.body ?? `version ${opts.seq}`).length,
          sha256: 'a'.repeat(64),
          mediaType: 'text/markdown',
        },
      ],
    },
    canPublish: true,
    canReview: true,
  };
}

function makeAppArtifact(seq: number, id = ID): ArtifactResponse {
  return {
    artifact: {
      id,
      ref: `scion://artifact/${id}`,
      scopeKind: 'project',
      scopeRef: 'proj-1',
      ownerKind: 'agent',
      ownerRef: 'agent-app',
      title: 'Live App',
      currentSeq: seq,
      createdAt: '2026-04-01T00:00:00Z',
      updatedAt: '2026-04-01T00:00:00Z',
    },
    version: {
      seq,
      ref: `scion://artifact/${id}@${seq}`,
      kind: 'publish',
      entryPath: 'index.html',
      totalBytes: 512,
      fileCount: 2,
      createdAt: '2026-04-01T00:00:00Z',
      state: 'ready',
      files: [
        { path: 'index.html', size: 256, sha256: 'a'.repeat(64), mediaType: 'text/html' },
        {
          path: 'scion-app.json',
          size: 256,
          sha256: 'b'.repeat(64),
          mediaType: 'application/json',
        },
      ],
    },
    canPublish: true,
    canReview: true,
  };
}

function makeBaseAppSnapshot(
  overrides: Partial<ArtifactAppStateSnapshot> = {}
): ArtifactAppStateSnapshot {
  return {
    mounted: true,
    artifactId: ID,
    seq: 1,
    isCurrentVersion: true,
    appVersionDetected: true,
    appEnabled: true,
    ownerDisplayName: 'App Agent',
    ownerAvailability: 'available',
    actions: [],
    bridgeReady: true,
    bridgeTimedOut: false,
    appSupported: true,
    reviewSupported: false,
    diagnostic: '',
    bindingExpired: false,
    reviewGestureBlocking: false,
    pendingProposal: null,
    submitting: false,
    unavailableRetry: false,
    dialogError: '',
    activeRequest: null,
    polling: false,
    statusError: '',
    panelOpen: true,
    stateDeclared: false,
    autoConfirm: false,
    autoConfirmPausedReason: '',
    canModify: false,
    modifyComposerOpen: false,
    modifySubmitting: false,
    modifyError: '',
    observedCurrentSeq: 0,
    ...overrides,
  };
}

function setVisibility(state: 'visible' | 'hidden'): void {
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    value: state,
  });
  document.dispatchEvent(new Event('visibilitychange'));
}

async function mountPage(path: string): Promise<ScionPageArtifactDetail> {
  window.history.replaceState({}, '', path);
  const el = document.createElement('scion-page-artifact-detail') as ScionPageArtifactDetail;
  el.pageData = {
    path,
    title: 'Artifact',
    user: { id: 'user-ada', email: 'ada@example.test', name: 'Ada', role: 'member' },
  };
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot?.querySelector('.header-actions')).not.toBeNull();
  });
  await el.updateComplete;
  return el;
}

describe('artifact-detail live refresh (ptone/scion#12794)', () => {
  beforeAll(async () => {
    await import('./artifact-detail.js');
  });

  beforeEach(() => {
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);
    window.sessionStorage.clear();
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      value: 'visible',
    });
    setFeatureFlag(ARTIFACTS_LIVE_REFRESH_FLAG, true);
    setFeatureFlag(ARTIFACTS_APPS_FLAG, true);
  });

  afterEach(() => {
    vi.useRealTimers();
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
    window.sessionStorage.clear();
    vi.unstubAllGlobals();
    window.history.replaceState({}, '', '/');
  });

  function stubTextHub(opts: {
    id?: string;
    initialSeq?: number;
    currentSeq?: number;
    scopeKind?: string;
  }): {
    setLatestSeq: (seq: number) => void;
    getArtifactFetches: () => number;
  } {
    const id = opts.id ?? ID;
    let latestSeq = opts.currentSeq ?? opts.initialSeq ?? 1;
    let artifactFetches = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith(`/api/v1/artifacts/${id}/versions`)) {
          const meta = makeTextArtifact({ id, seq: latestSeq, scopeKind: opts.scopeKind });
          return Promise.resolve(
            new Response(JSON.stringify({ versions: [meta.version] }), { status: 200 })
          );
        }
        if (url.includes(`/api/v1/artifacts/${id}/versions/`)) {
          const m = url.match(/\/versions\/(\d+)/);
          const reqSeq = m ? Number(m[1]) : latestSeq;
          if (url.includes('/files/')) {
            return Promise.resolve(new Response(`# Body v${reqSeq}`, { status: 200 }));
          }
          artifactFetches++;
          return Promise.resolve(
            new Response(
              JSON.stringify(
                makeTextArtifact({
                  id,
                  seq: reqSeq,
                  currentSeq: latestSeq,
                  scopeKind: opts.scopeKind,
                })
              ),
              { status: 200 }
            )
          );
        }
        if (url.endsWith(`/api/v1/artifacts/${id}`)) {
          artifactFetches++;
          return Promise.resolve(
            new Response(
              JSON.stringify(makeTextArtifact({ id, seq: latestSeq, scopeKind: opts.scopeKind })),
              { status: 200 }
            )
          );
        }
        return Promise.resolve(new Response(JSON.stringify({}), { status: 200 }));
      })
    );

    return {
      setLatestSeq(seq: number) {
        latestSeq = seq;
      },
      getArtifactFetches: () => artifactFetches,
    };
  }

  it('hides Live toggle and opens no SSE stream when hub.artifacts_live_refresh is off', async () => {
    setFeatureFlag(ARTIFACTS_LIVE_REFRESH_FLAG, false);
    stubTextHub({ initialSeq: 1 });
    const el = await mountPage(`/projects/proj-1/artifacts/${ID}`);

    expect(el.shadowRoot!.querySelector('[data-testid="artifact-live-toggle"]')).toBeNull();
    expect(FakeEventSource.instances).toHaveLength(0);
  });

  it('connects SSE only while visible, closes on hidden, and catches up on return', async () => {
    stubTextHub({ initialSeq: 1 });
    const el = await mountPage(`/projects/proj-1/artifacts/${ID}`);

    expect(FakeEventSource.instances).toHaveLength(1);
    expect(FakeEventSource.instances[0].url).toBe(`/api/v1/artifacts/${ID}/changes?afterSeq=1`);
    expect(FakeEventSource.instances[0].closed).toBe(false);

    // Tab goes hidden -> SSE closes immediately.
    setVisibility('hidden');
    expect(FakeEventSource.instances[0].closed).toBe(true);

    // Tab returns visible -> reopens SSE and catches up via ?afterSeq.
    setVisibility('visible');
    expect(FakeEventSource.instances).toHaveLength(2);
    expect(FakeEventSource.instances[1].url).toBe(`/api/v1/artifacts/${ID}/changes?afterSeq=1`);
    expect(FakeEventSource.instances[1].closed).toBe(false);

    // Server emits catch-up version event; with Live Off (default), shows quiet v3 available without reloading.
    FakeEventSource.instances[1].emit('version', { currentSeq: 3 });
    await el.updateComplete;
    const avail = el.shadowRoot!.querySelector('[data-testid="artifact-live-available"]');
    expect(avail?.textContent?.trim()).toBe('v3 available');

    el.remove();
    expect(FakeEventSource.instances[1].closed).toBe(true);
  });

  it('does not open SSE on pinned historical views or attachment-scoped artifacts', async () => {
    stubTextHub({ initialSeq: 1, currentSeq: 3 });
    const pinned = await mountPage(`/projects/proj-1/artifacts/${ID}/v/1`);
    expect(FakeEventSource.instances).toHaveLength(0);
    expect(pinned.shadowRoot!.querySelector('[data-testid="artifact-live-toggle"]')).toBeNull();
    expect(
      pinned
        .shadowRoot!.querySelector('[data-testid="artifact-live-available"]')
        ?.textContent?.trim()
    ).toBe('v3 available');
    pinned.remove();

    stubTextHub({ id: ID_OTHER, initialSeq: 1, scopeKind: 'attachment' });
    const attachment = await mountPage(`/projects/proj-1/artifacts/${ID_OTHER}`);
    expect(FakeEventSource.instances).toHaveLength(0);
    expect(attachment.shadowRoot!.querySelector('[data-testid="artifact-live-toggle"]')).toBeNull();
  });

  it('handles reconnect with jitter using latest cursor and stops cleanly on revoked without spin-looping', async () => {
    vi.useFakeTimers();
    stubTextHub({ initialSeq: 1 });
    const el = await mountPage(`/projects/proj-1/artifacts/${ID}`);
    expect(FakeEventSource.instances).toHaveLength(1);

    // Advance cursor to 2, then receive server reconnect event.
    FakeEventSource.instances[0].emit('version', { currentSeq: 2 });
    FakeEventSource.instances[0].emit('reconnect', { reason: 'max_age' });
    expect(FakeEventSource.instances[0].closed).toBe(true);
    expect(FakeEventSource.instances).toHaveLength(1);

    await vi.advanceTimersByTimeAsync(800);
    expect(FakeEventSource.instances).toHaveLength(2);
    expect(FakeEventSource.instances[1].url).toBe(`/api/v1/artifacts/${ID}/changes?afterSeq=2`);

    // Receive revoked -> closes stream and never reconnects even after long time.
    FakeEventSource.instances[1].emit('revoked', { reason: 'unauthorized' });
    expect(FakeEventSource.instances[1].closed).toBe(true);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(FakeEventSource.instances).toHaveLength(2);

    // Returning to visible after revocation also does not spin-loop.
    setVisibility('hidden');
    setVisibility('visible');
    await vi.advanceTimersByTimeAsync(5_000);
    expect(FakeEventSource.instances).toHaveLength(2);
    el.remove();
  });

  it('persists Live toggle per-artifact in sessionStorage (default Off) without bleeding to other artifacts', async () => {
    stubTextHub({ id: ID, initialSeq: 1 });
    const el1 = await mountPage(`/projects/proj-1/artifacts/${ID}`);
    const toggle1 = el1.shadowRoot!.querySelector(
      '[data-testid="artifact-live-toggle"]'
    ) as HTMLButtonElement;
    expect(toggle1.tagName).toBe('BUTTON');
    expect(toggle1.getAttribute('aria-pressed')).toBe('false');

    toggle1.click();
    await el1.updateComplete;
    expect(toggle1.getAttribute('aria-pressed')).toBe('true');
    expect(window.sessionStorage.getItem(`scion:artifact:live:v1:${ID}`)).toBe('1');
    el1.remove();

    // Remount same artifact -> Live stays On.
    const el1Reload = await mountPage(`/projects/proj-1/artifacts/${ID}`);
    const toggle1Reload = el1Reload.shadowRoot!.querySelector(
      '[data-testid="artifact-live-toggle"]'
    ) as HTMLButtonElement;
    expect(toggle1Reload.getAttribute('aria-pressed')).toBe('true');
    el1Reload.remove();

    // Different artifact -> defaults to Off.
    stubTextHub({ id: ID_OTHER, initialSeq: 1 });
    const el2 = await mountPage(`/projects/proj-1/artifacts/${ID_OTHER}`);
    const toggle2 = el2.shadowRoot!.querySelector(
      '[data-testid="artifact-live-toggle"]'
    ) as HTMLButtonElement;
    expect(toggle2.getAttribute('aria-pressed')).toBe('false');
  });

  it('coalesces v2, v3, v4 directly to v4 after 300ms settle delay and cancels if guard re-engages', async () => {
    vi.useFakeTimers();
    const hub = stubTextHub({ initialSeq: 1 });
    const el = await mountPage(`/projects/proj-1/artifacts/${ID}`);
    const toggle = el.shadowRoot!.querySelector(
      '[data-testid="artifact-live-toggle"]'
    ) as HTMLButtonElement;
    toggle.click();
    await el.updateComplete;

    const initialFetches = hub.getArtifactFetches();
    const internal = el as unknown as {
      editing: boolean;
      data: ArtifactResponse | null;
    };

    // Engage editing guard, then emit v2, v3, v4.
    internal.editing = true;
    await el.updateComplete;

    hub.setLatestSeq(2);
    FakeEventSource.instances[0].emit('version', { currentSeq: 2 });
    hub.setLatestSeq(3);
    FakeEventSource.instances[0].emit('version', { currentSeq: 3 });
    hub.setLatestSeq(4);
    FakeEventSource.instances[0].emit('version', { currentSeq: 4 });
    await el.updateComplete;

    // Still deferred while editing; zero extra reloads happened.
    expect(hub.getArtifactFetches()).toBe(initialFetches);
    expect(internal.data?.version?.seq).toBe(1);

    // Clear editing guard -> 300ms settle timer starts (not reloaded yet at 200ms).
    internal.editing = false;
    await el.updateComplete;
    await vi.advanceTimersByTimeAsync(200);
    expect(hub.getArtifactFetches()).toBe(initialFetches);

    // Re-engage guard before 300ms -> settle timer is canceled!
    internal.editing = true;
    await el.updateComplete;
    await vi.advanceTimersByTimeAsync(500);
    expect(hub.getArtifactFetches()).toBe(initialFetches);

    // Clear guard again and let 300ms settle elapse -> single reload jumps directly v1 -> v4.
    internal.editing = false;
    await el.updateComplete;
    await vi.advanceTimersByTimeAsync(310);

    expect(hub.getArtifactFetches()).toBe(initialFetches + 1);
    expect(internal.data?.version?.seq).toBe(4);
  });

  it('defers Live auto-reload for every interactive-app and HTML-review guard', async () => {
    vi.useFakeTimers();
    const hub = stubTextHub({ initialSeq: 1 });
    const el = await mountPage(`/projects/proj-1/artifacts/${ID}`);
    (
      el.shadowRoot!.querySelector('[data-testid="artifact-live-toggle"]') as HTMLButtonElement
    ).click();
    await el.updateComplete;

    const internal = el as unknown as {
      appState: ArtifactAppStateSnapshot | null;
      htmlReviewArmed: boolean;
      htmlPanelState: {
        canComment: boolean;
        busy: boolean;
        openThreads: unknown[];
        validTargets: unknown[];
        pendingItems: unknown[];
        activeThreadId: string | null;
        hasPendingWork?: boolean;
      };
      publishOpen: boolean;
      reviewing: boolean;
      data: ArtifactResponse | null;
    };

    const guards: Array<{ name: string; engage: () => void; clear: () => void }> = [
      {
        name: 'pendingProposal',
        engage: () => {
          internal.appState = makeBaseAppSnapshot({
            pendingProposal: {
              mountId: 'm-1',
              generation: 1,
              correlationId: 'c-1',
              ownerDisplayName: 'App Agent',
              action: { name: 'act', title: 'Act', inputSchema: { fields: [] } },
              normalizedInput: {},
            },
          });
        },
        clear: () => {
          internal.appState = makeBaseAppSnapshot();
        },
      },
      {
        name: 'submitting',
        engage: () => {
          internal.appState = makeBaseAppSnapshot({ submitting: true });
        },
        clear: () => {
          internal.appState = makeBaseAppSnapshot();
        },
      },
      {
        name: 'modifyComposerOpen',
        engage: () => {
          internal.appState = makeBaseAppSnapshot({ modifyComposerOpen: true });
        },
        clear: () => {
          internal.appState = makeBaseAppSnapshot({ modifyComposerOpen: false });
        },
      },
      {
        name: 'non-terminal activeRequest',
        engage: () => {
          internal.appState = makeBaseAppSnapshot({
            activeRequest: {
              id: 'req-1',
              seq: 1,
              action: 'act',
              state: 'queued',
              revision: 1,
              createdAt: '2026-04-01T00:00:00Z',
            },
          });
        },
        clear: () => {
          internal.appState = makeBaseAppSnapshot({
            activeRequest: {
              id: 'req-1',
              seq: 1,
              action: 'act',
              state: 'completed',
              revision: 2,
              createdAt: '2026-04-01T00:00:00Z',
            },
          });
        },
      },
      {
        name: 'reviewGestureBlocking',
        engage: () => {
          internal.appState = makeBaseAppSnapshot({ reviewGestureBlocking: true });
        },
        clear: () => {
          internal.appState = makeBaseAppSnapshot({ reviewGestureBlocking: false });
        },
      },
      {
        name: 'htmlReviewDraft',
        engage: () => {
          internal.htmlPanelState = { ...internal.htmlPanelState, hasPendingWork: true };
        },
        clear: () => {
          internal.htmlPanelState = { ...internal.htmlPanelState, hasPendingWork: false };
        },
      },
      {
        name: 'publishOpen',
        engage: () => {
          internal.publishOpen = true;
        },
        clear: () => {
          internal.publishOpen = false;
        },
      },
    ];

    let seq = 1;
    for (const guard of guards) {
      guard.engage();
      await el.updateComplete;

      const beforeFetches = hub.getArtifactFetches();
      seq++;
      hub.setLatestSeq(seq);
      FakeEventSource.instances[0].emit('version', { currentSeq: seq });
      await el.updateComplete;
      await vi.advanceTimersByTimeAsync(500);
      expect(hub.getArtifactFetches(), `should defer while ${guard.name}`).toBe(beforeFetches);

      guard.clear();
      await el.updateComplete;
      await vi.advanceTimersByTimeAsync(310);
      expect(hub.getArtifactFetches(), `should reload after ${guard.name} clears`).toBe(
        beforeFetches + 1
      );
      expect(internal.data?.version?.seq).toBe(seq);
    }
  });

  it('uses unpinned ?app=expanded URL on latest and remounts interactive app resetting autoConfirm on v1 -> v2 live reload (SEC-12472-2)', async () => {
    let latestSeq = 1;
    const loadCalls: Array<{ seq: number; mountId: string }> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith(`/api/v1/artifacts/${ID}/versions`)) {
          return Promise.resolve(
            new Response(JSON.stringify({ versions: [makeAppArtifact(latestSeq).version] }), {
              status: 200,
            })
          );
        }
        if (
          url.endsWith(`/api/v1/artifacts/${ID}/versions/${latestSeq}/view`) &&
          method === 'POST'
        ) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                url: `/api/v1/artifacts/view/cap-v${latestSeq}/index.html`,
                expiresAt: '2099-01-01T00:00:00Z',
              }),
              { status: 200 }
            )
          );
        }
        if (url.endsWith(`/api/v1/artifacts/${ID}/app/load`) && method === 'POST') {
          const rawBody = typeof init?.body === 'string' ? init.body : '{}';
          const body = JSON.parse(rawBody) as { seq: number; mountId: string };
          loadCalls.push(body);
          return Promise.resolve(
            new Response(
              JSON.stringify({
                enabled: true,
                artifactId: ID,
                seq: body.seq,
                digest: `digest-v${body.seq}`,
                binding: `binding-v${body.seq}`,
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                ownerDisplayName: 'Live App Agent',
                ownerAvailability: 'available',
                actions: [{ name: 'ping', title: 'Ping', inputSchema: { fields: [] } }],
              }),
              { status: 200 }
            )
          );
        }
        if (url.endsWith(`/api/v1/artifacts/${ID}`)) {
          return Promise.resolve(
            new Response(JSON.stringify(makeAppArtifact(latestSeq)), { status: 200 })
          );
        }
        return Promise.resolve(new Response(JSON.stringify({}), { status: 200 }));
      })
    );

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}`);
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.untrusted iframe')).not.toBeNull();
    });

    // Unpinned latest URL for interactive app open-in-new-tab (binding decision).
    const openNewTab = el.shadowRoot!.querySelector('.html-open-new-tab');
    expect(openNewTab?.getAttribute('href')).toBe(`/projects/proj-1/artifacts/${ID}?app=expanded`);

    // Bootstrap v1 app iframe and turn autoConfirm ON.
    const wireIframe = (iframe: HTMLIFrameElement): void => {
      Object.defineProperty(iframe, 'contentWindow', {
        configurable: true,
        value: {
          postMessage(msg: unknown, _origin: string, transfer?: Transferable[]) {
            const m = msg as Record<string, unknown>;
            if (m.type === 'scion.app.v1:bootstrap' && transfer?.[0]) {
              const port = transfer[0] as MessagePort;
              port.start();
              port.postMessage({
                protocol: 'scion.app.v1',
                type: 'ready',
                mountId: m.mountId,
                generation: m.generation,
                correlationId: 'frame:ready',
                payload: { channels: ['app'], file: 'index.html' },
              });
            }
          },
        },
      });
      iframe.dispatchEvent(new Event('load'));
    };

    const iframe1 = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    wireIframe(iframe1);
    const internal = el as unknown as {
      appController: { setAutoConfirm: (enabled: boolean) => void } | null;
      appState: ArtifactAppStateSnapshot | null;
    };
    await vi.waitFor(() => {
      expect(loadCalls).toHaveLength(1);
      expect(internal.appState?.appEnabled).toBe(true);
    });

    internal.appController!.setAutoConfirm(true);
    await el.updateComplete;
    expect(internal.appState?.autoConfirm).toBe(true);
    const v1Key = `scion:app:autoconfirm:v1:user-ada:${ID}:1:digest-v1`;
    expect(window.sessionStorage.getItem(v1Key)).toBe('1');

    // Enable Live toggle (waits for fresh /app/load readiness check), then emit v2 over SSE.
    const liveToggle = el.shadowRoot!.querySelector(
      '[data-testid="artifact-live-toggle"]'
    ) as HTMLButtonElement;
    liveToggle.click();
    await vi.waitFor(() => {
      expect(liveToggle.getAttribute('aria-pressed')).toBe('true');
    });

    latestSeq = 2;
    FakeEventSource.instances[0].emit('version', { currentSeq: 2 });

    await vi.waitFor(() => {
      const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement | null;
      expect(iframe?.getAttribute('src')).toBe('/api/v1/artifacts/view/cap-v2/index.html');
    });

    // Simulate iframe load of v2 capability URL.
    const iframe2 = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    wireIframe(iframe2);

    await vi.waitFor(() => {
      expect(loadCalls.some((c) => c.seq === 2)).toBe(true);
    });
    const v2Load = loadCalls.find((c) => c.seq === 2)!;
    expect(v2Load.seq).toBe(2);
    expect(v2Load.mountId).not.toBe(loadCalls[0].mountId);
    expect(internal.appState?.autoConfirm).toBe(false);
    expect(internal.appState?.autoConfirmPausedReason).toBe(
      'Confirmation turned back on after update to v2.'
    );
    expect(window.sessionStorage.getItem(v1Key)).toBeNull();
  });

  it('closes live stream, cancels timers, resets live state, and purges sessionStorage on account teardown', async () => {
    vi.useFakeTimers();
    const hub = stubTextHub({ initialSeq: 1 });
    const el = await mountPage(`/projects/proj-1/artifacts/${ID}`);
    const toggle = el.shadowRoot!.querySelector(
      '[data-testid="artifact-live-toggle"]'
    ) as HTMLButtonElement;
    toggle.click();
    await el.updateComplete;

    // Seed another artifact's live preference and an unrelated key to verify prefix-scoped purge.
    window.sessionStorage.setItem(`scion:artifact:live:v1:${ID_OTHER}`, '1');
    window.sessionStorage.setItem('unrelated:key', 'keep');

    const internal = el as unknown as {
      editing: boolean;
      liveEnabled: boolean;
      pendingLiveReloadSeq: number;
      pendingAppVersionTransition: { prevSeq: number; nextSeq: number; resetReason: string } | null;
      standaloneAppState: ArtifactAppStateSnapshot | null;
    };

    // Queue a deferred reload so liveSettleTimer is armed, and trigger a reconnect timer.
    internal.editing = true;
    internal.pendingAppVersionTransition = { prevSeq: 1, nextSeq: 2, resetReason: 'reset' };
    internal.standaloneAppState = makeBaseAppSnapshot();
    await el.updateComplete;

    hub.setLatestSeq(2);
    FakeEventSource.instances[0].emit('version', { currentSeq: 2 });
    internal.editing = false;
    await el.updateComplete;

    // Also schedule a reconnect timer via stream error before teardown.
    FakeEventSource.instances[0].triggerError();
    const fetchesBefore = hub.getArtifactFetches();
    const instancesBefore = FakeEventSource.instances.length;

    // Dispatch account teardown event.
    window.dispatchEvent(new CustomEvent(ACCOUNT_TEARDOWN_EVENT));
    await el.updateComplete;

    expect(FakeEventSource.instances[0].closed).toBe(true);
    expect(internal.liveEnabled).toBe(false);
    expect(internal.pendingLiveReloadSeq).toBe(0);
    expect(internal.pendingAppVersionTransition).toBeNull();
    expect(internal.standaloneAppState).toBeNull();
    expect(
      el
        .shadowRoot!.querySelector('[data-testid="artifact-live-toggle"]')
        ?.getAttribute('aria-pressed')
    ).toBe('false');
    expect(window.sessionStorage.getItem(`scion:artifact:live:v1:${ID}`)).toBeNull();
    expect(window.sessionStorage.getItem(`scion:artifact:live:v1:${ID_OTHER}`)).toBeNull();
    expect(window.sessionStorage.getItem('unrelated:key')).toBe('keep');

    // Advancing timers must not fire any canceled settle reload or reconnect stream.
    await vi.advanceTimersByTimeAsync(60_000);
    expect(hub.getArtifactFetches()).toBe(fetchesBefore);
    expect(FakeEventSource.instances).toHaveLength(instancesBefore);
  });

  it('gates interactive-app Live on owner readiness, supports Cancel and authorized resumeOnly wake, and keeps saved pref silent when asleep', async () => {
    setFeatureFlag(ARTIFACTS_APPS_FLAG, true);
    let ownerAvailability: 'suspended' | 'available' = 'suspended';
    let ownerWaking = false;
    const startCalls: Array<{ url: string; body: Record<string, unknown> }> = [];
    const requestCalls: string[] = [];

    // Pre-seed saved Live preference: on load with a suspended owner it MUST
    // stay off, never open the Resume dialog, and never call /start.
    window.sessionStorage.setItem(`scion:artifact:live:v1:${ID}`, '1');

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith(`/api/v1/artifacts/${ID}/versions`)) {
          return Promise.resolve(
            new Response(
              JSON.stringify({ versions: [makeAppArtifact(1).version], nextCursor: '' }),
              { status: 200 }
            )
          );
        }
        if (url.endsWith(`/api/v1/artifacts/${ID}/versions/1/view`)) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                url: '/api/v1/artifacts/view/cap-v1/index.html',
                expiresAt: new Date(Date.now() + 60_000).toISOString(),
              }),
              { status: 200 }
            )
          );
        }
        if (url.endsWith(`/api/v1/artifacts/${ID}/app/requests`) && method === 'POST') {
          requestCalls.push(url);
          return Promise.resolve(new Response(JSON.stringify({}), { status: 202 }));
        }
        if (url.endsWith(`/api/v1/artifacts/${ID}/app/load`) && method === 'POST') {
          const rawBody = typeof init?.body === 'string' ? init.body : '{}';
          const body = JSON.parse(rawBody) as { seq: number; mountId: string };
          return Promise.resolve(
            new Response(
              JSON.stringify({
                enabled: true,
                artifactId: ID,
                seq: body.seq,
                digest: 'digest-v1',
                binding: 'binding-v1',
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                ownerAgentId: 'agent-app',
                ownerDisplayName: 'Live App Agent',
                ownerAvailability,
                ownerWaking,
                canResumeOwner: true,
                actions: [],
              }),
              { status: 200 }
            )
          );
        }
        if (url.endsWith('/api/v1/agents/agent-app/start') && method === 'POST') {
          const rawBody = typeof init?.body === 'string' ? init.body : '{}';
          startCalls.push({ url, body: JSON.parse(rawBody) as Record<string, unknown> });
          ownerAvailability = 'available';
          ownerWaking = false;
          return Promise.resolve(new Response(JSON.stringify({}), { status: 200 }));
        }
        if (url.endsWith(`/api/v1/artifacts/${ID}`)) {
          return Promise.resolve(new Response(JSON.stringify(makeAppArtifact(1)), { status: 200 }));
        }
        return Promise.resolve(new Response(JSON.stringify({}), { status: 200 }));
      })
    );

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}`);
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="artifact-live-toggle"]')).not.toBeNull();
    });

    const toggle = el.shadowRoot!.querySelector(
      '[data-testid="artifact-live-toggle"]'
    ) as HTMLButtonElement;
    // Saved Live pref must NOT claim Live, open dialog, or send /start while owner is asleep.
    expect(toggle.getAttribute('aria-pressed')).toBe('false');
    expect(el.shadowRoot!.querySelector('scion-app-resume-dialog')).toBeNull();
    expect(startCalls).toHaveLength(0);

    // Explicit Live click opens the Resume agent dialog while keeping Live off.
    toggle.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-resume-dialog')).not.toBeNull();
    });
    expect(toggle.getAttribute('aria-pressed')).toBe('false');

    // Cancel closes dialog, sends zero /start calls and zero app actions.
    const dialog1 = el.shadowRoot!.querySelector('scion-app-resume-dialog')!;
    (dialog1.shadowRoot!.querySelector('[data-testid="app-resume-cancel"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-resume-dialog')).toBeNull();
    });
    expect(toggle.getAttribute('aria-pressed')).toBe('false');
    expect(startCalls).toHaveLength(0);
    expect(requestCalls).toHaveLength(0);

    // Explicit Live click again -> click Resume agent -> sends resumeOnly + expectedAgentId -> Live turns ON.
    toggle.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-resume-dialog')).not.toBeNull();
    });
    const dialog2 = el.shadowRoot!.querySelector('scion-app-resume-dialog')!;
    (
      dialog2.shadowRoot!.querySelector('[data-testid="app-resume-confirm"]') as HTMLElement
    ).click();

    await vi.waitFor(
      () => {
        expect(toggle.getAttribute('aria-pressed')).toBe('true');
      },
      { timeout: 5000 }
    );
    expect(startCalls).toHaveLength(1);
    expect(startCalls[0].body).toEqual({
      resumeOnly: true,
      expectedAgentId: 'agent-app',
    });
    expect(requestCalls).toHaveLength(0);
    expect(el.shadowRoot!.querySelector('scion-app-resume-dialog')).toBeNull();
  });
});
