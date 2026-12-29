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
import { APP_BOOTSTRAP_TYPE, APP_BRIDGE_PROTOCOL } from './app-bridge.js';
import { HTML_REVIEW_PROTOCOL } from '../artifact-review/html-review-bridge.js';

const SKILL_DIR = resolve(
  process.cwd(),
  '../resources/platform_skills/scion-artifacts/interactive-app'
);
const HELPER_JS = readFileSync(resolve(SKILL_DIR, 'scion-app-helper.js'), 'utf8');
const OPTIMISTIC_JS = readFileSync(resolve(SKILL_DIR, 'scion-optimistic-helper.js'), 'utf8');
const TTT_DIR = resolve(SKILL_DIR, 'examples/tictactoe');
const TTT_HTML = readFileSync(resolve(TTT_DIR, 'index.html'), 'utf8');
const TTT_APP_JS = readFileSync(resolve(TTT_DIR, 'app.js'), 'utf8');

const LEGACY_TTT_DIR = resolve(process.cwd(), '../pkg/mcpserver/testdata/interactive-tictactoe');
const LEGACY_TTT_HTML = readFileSync(resolve(LEGACY_TTT_DIR, 'index.html'), 'utf8');
const LEGACY_TTT_APP_JS = readFileSync(resolve(LEGACY_TTT_DIR, 'app.js'), 'utf8');

interface PortMsg {
  protocol: string;
  mountId: string;
  generation: number;
  type: string;
  correlationId?: string;
  payload?: Record<string, unknown>;
  tag?: string;
}

interface MountedApp {
  port1: MessagePort;
  port2: MessagePort;
  received: PortMsg[];
  mountId: string;
  generation: number;
  sendApp: (type: string, correlationId: string, payload?: Record<string, unknown>) => void;
  sendReview: (msg: Record<string, unknown>) => void;
  sendState: (revision: number, state: Record<string, string | number | boolean>) => void;
  rebootstrap: (nextGen: number) => MessageChannel;
  proposals: () => PortMsg[];
  reviewSelections: () => PortMsg[];
  cleanup: () => void;
}

function makeBaseState(
  overrides: Partial<Record<string, string | number | boolean>> = {}
): Record<string, string | number | boolean> {
  return {
    c0: '_',
    c1: '_',
    c2: '_',
    c3: '_',
    c4: '_',
    c5: '_',
    c6: '_',
    c7: '_',
    c8: '_',
    turn: 'X',
    status: 'playing',
    win_line: 'none',
    move_count: 0,
    history: '',
    x_wins: 0,
    o_wins: 0,
    draws: 0,
    game_number: 1,
    ...overrides,
  };
}

function flushPort(): Promise<void> {
  return new Promise((r) => setTimeout(r, 15));
}

function extractBodyContent(html: string): string {
  const match = html.match(/<body[^>]*>([\s\S]*?)<\/body>/i);
  const body = match ? match[1] : html;
  return body.replace(/<script[^>]*>[\s\S]*?<\/script>/gi, '');
}

async function mountBundle(opts: {
  html: string;
  appJs: string;
  withOptimistic: boolean;
  channels?: string[];
}): Promise<MountedApp> {
  document.body.innerHTML = extractBodyContent(opts.html);

  const win = window as unknown as Record<string, unknown>;
  delete win.scionApp;
  delete win.scionOptimistic;

  // Track listeners registered on shared jsdom window/document so cleanup()
  // restores a pristine environment between tests.
  const trackedListeners: Array<{
    target: EventTarget;
    type: string;
    listener: EventListenerOrEventListenerObject;
    options?: boolean | AddEventListenerOptions;
  }> = [];
  const origDocAdd = document.addEventListener.bind(document);
  const origWinAdd = window.addEventListener.bind(window);
  document.addEventListener = function (
    type: string,
    listener: EventListenerOrEventListenerObject,
    options?: boolean | AddEventListenerOptions
  ) {
    trackedListeners.push({ target: document, type, listener, options });
    return origDocAdd(type, listener, options);
  } as typeof document.addEventListener;
  window.addEventListener = function (
    type: string,
    listener: EventListenerOrEventListenerObject,
    options?: boolean | AddEventListenerOptions
  ) {
    trackedListeners.push({ target: window, type, listener, options });
    return origWinAdd(type, listener, options);
  } as typeof window.addEventListener;

  try {
    // Load classic scripts in bundle order.
    // eslint-disable-next-line @typescript-eslint/no-implied-eval
    new Function(HELPER_JS)();
    if (opts.withOptimistic) {
      // eslint-disable-next-line @typescript-eslint/no-implied-eval
      new Function(OPTIMISTIC_JS)();
    }
    // eslint-disable-next-line @typescript-eslint/no-implied-eval
    new Function(opts.appJs)();
  } finally {
    document.addEventListener = origDocAdd;
    window.addEventListener = origWinAdd;
  }

  let channel = new MessageChannel();
  const received: PortMsg[] = [];
  const mountId = 'mount-opt-test';
  let generation = 1;
  const openChannels: MessageChannel[] = [channel];

  function bindPort1(ch: MessageChannel): void {
    ch.port1.onmessage = (e: MessageEvent) => {
      received.push(e.data as PortMsg);
    };
    ch.port1.start();
  }

  bindPort1(channel);

  window.dispatchEvent(
    new MessageEvent('message', {
      data: {
        type: APP_BOOTSTRAP_TYPE,
        mountId,
        generation,
        theme: 'light',
        tokens: { '--scion-surface': '#ffffff' },
        channels: opts.channels ?? ['app', 'review'],
      },
      ports: [channel.port2],
    })
  );
  await flushPort();

  const sendApp = (
    type: string,
    correlationId: string,
    payload: Record<string, unknown> = {}
  ): void => {
    channel.port1.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId,
      generation,
      type,
      correlationId,
      payload,
    });
  };

  const sendReview = (msg: Record<string, unknown>): void => {
    channel.port1.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId,
      generation,
      ...msg,
    });
  };

  const sendState = (revision: number, state: Record<string, string | number | boolean>): void => {
    sendApp('state', 'shell:state', { revision, state });
  };

  const rebootstrap = (nextGen: number): MessageChannel => {
    generation = nextGen;
    channel = new MessageChannel();
    openChannels.push(channel);
    bindPort1(channel);
    window.dispatchEvent(
      new MessageEvent('message', {
        data: {
          type: APP_BOOTSTRAP_TYPE,
          mountId,
          generation,
          theme: 'light',
          tokens: { '--scion-surface': '#ffffff' },
          channels: opts.channels ?? ['app', 'review'],
        },
        ports: [channel.port2],
      })
    );
    return channel;
  };

  return {
    get port1() {
      return channel.port1;
    },
    get port2() {
      return channel.port2;
    },
    received,
    mountId,
    get generation() {
      return generation;
    },
    sendApp,
    sendReview,
    sendState,
    rebootstrap,
    proposals: () =>
      received.filter((m) => m.protocol === APP_BRIDGE_PROTOCOL && m.type === 'propose'),
    reviewSelections: () =>
      received.filter((m) => m.protocol === HTML_REVIEW_PROTOCOL && m.type === 'selection'),
    cleanup: () => {
      for (const l of trackedListeners) {
        l.target.removeEventListener(l.type, l.listener, l.options);
      }
      for (const ch of openChannels) {
        try {
          ch.port1.close();
          ch.port2.close();
        } catch {
          // ignore
        }
      }
      document.body.innerHTML = '';
      delete win.scionApp;
      delete win.scionOptimistic;
    },
  };
}

describe('Optimistic-update helper & worked Tic-Tac-Toe example', () => {
  let mounted: MountedApp | null = null;

  beforeEach(() => {
    vi.useRealTimers();
  });

  afterEach(() => {
    mounted?.cleanup();
    mounted = null;
    vi.useRealTimers();
  });

  it('paints a pending mark immediately on play click (never pointerdown), keeps turn/score unchanged through accepted, and promotes to solid on matching saved state', async () => {
    mounted = await mountBundle({ html: TTT_HTML, appJs: TTT_APP_JS, withOptimistic: true });
    mounted.sendState(0, makeBaseState());
    await flushPort();

    const cell4 = document.querySelector<HTMLButtonElement>('.cell[data-cell="4"]')!;
    const mark4 = cell4.querySelector<HTMLElement>('.mark')!;

    // pointerdown alone must NEVER paint a pending mark or send propose.
    cell4.dispatchEvent(new Event('pointerdown', { bubbles: true, cancelable: true }));
    expect(cell4.classList.contains('is-pending')).toBe(false);
    expect(mark4.textContent).toBe('');
    expect(mounted.proposals()).toHaveLength(0);

    // Play click paints faded pending X + pending dot immediately.
    cell4.click();
    expect(cell4.classList.contains('is-pending')).toBe(true);
    expect(mark4.classList.contains('is-pending-mark')).toBe(true);
    expect(mark4.textContent).toBe('X');
    expect(cell4.getAttribute('aria-label')).toBe('Cell B2, pending X');

    // Turn, move count, and scores stay on saved state while proposing.
    expect(document.getElementById('turn-indicator')?.textContent).toBe('X');
    expect(document.getElementById('move-counter')?.textContent).toBe('0 / 9');
    expect(document.getElementById('score-x')?.textContent).toBe('0');

    await flushPort();
    const props = mounted.proposals();
    expect(props).toHaveLength(1);
    expect(props[0].payload).toEqual({ action: 'make_move', input: { cell: 4 } });

    // accepted alone MUST NOT clear the pending mark or change turn/score.
    mounted.sendApp('accepted', props[0].correlationId!);
    await flushPort();
    expect(cell4.classList.contains('is-pending')).toBe(true);
    expect(mark4.classList.contains('is-pending-mark')).toBe(true);
    expect(mark4.textContent).toBe('X');
    expect(document.getElementById('turn-indicator')?.textContent).toBe('X');
    expect(document.getElementById('move-counter')?.textContent).toBe('0 / 9');

    // An unchanged saved-state push must also keep the mark pending.
    mounted.sendState(0, makeBaseState());
    await flushPort();
    expect(cell4.classList.contains('is-pending')).toBe(true);

    // Matching saved state promotes pending mark to solid and updates turn/counter.
    mounted.sendState(
      1,
      makeBaseState({
        c4: 'X',
        turn: 'O',
        move_count: 1,
        history: 'X:B2',
      })
    );
    await flushPort();
    expect(cell4.classList.contains('is-pending')).toBe(false);
    expect(cell4.classList.contains('is-occupied')).toBe(true);
    expect(mark4.classList.contains('is-pending-mark')).toBe(false);
    expect(mark4.textContent).toBe('X');
    expect(cell4.getAttribute('aria-label')).toBe('Cell B2, occupied by X');
    expect(document.getElementById('turn-indicator')?.textContent).toBe('O');
    expect(document.getElementById('move-counter')?.textContent).toBe('1 / 9');
  });

  it('never paints a pending mark or proposes an action during an armed Review gesture', async () => {
    mounted = await mountBundle({ html: TTT_HTML, appJs: TTT_APP_JS, withOptimistic: true });
    mounted.sendState(0, makeBaseState());
    await flushPort();

    mounted.sendReview({ type: 'enable' });
    mounted.sendReview({ type: 'arm' });
    await flushPort();

    const cell4 = document.querySelector<HTMLButtonElement>('.cell[data-cell="4"]')!;
    const mark4 = cell4.querySelector<HTMLElement>('.mark')!;

    // Observe every DOM mutation to prove no transient pending mark flashes.
    let sawPendingMutation = false;
    const observer = new MutationObserver(() => {
      if (cell4.classList.contains('is-pending') || mark4.textContent !== '') {
        sawPendingMutation = true;
      }
    });
    observer.observe(cell4, {
      attributes: true,
      subtree: true,
      characterData: true,
      childList: true,
    });

    cell4.dispatchEvent(new Event('pointerdown', { bubbles: true, cancelable: true }));
    cell4.click();
    await flushPort();
    observer.disconnect();

    expect(sawPendingMutation).toBe(false);
    expect(cell4.classList.contains('is-pending')).toBe(false);
    expect(mark4.textContent).toBe('');
    expect(mounted.proposals()).toHaveLength(0);
    expect(mounted.reviewSelections()).toHaveLength(1);
    expect(mounted.reviewSelections()[0].tag).toBe('board-grid');

    // Exiting Review does not replay any move; a fresh play click proposes once.
    mounted.sendReview({ type: 'cancel' });
    await flushPort();
    expect(mounted.proposals()).toHaveLength(0);

    cell4.click();
    await flushPort();
    expect(cell4.classList.contains('is-pending')).toBe(true);
    expect(mounted.proposals()).toHaveLength(1);

    // Arming Review during an already-pending move neither cancels nor replays it.
    mounted.sendReview({ type: 'arm' });
    await flushPort();
    expect(cell4.classList.contains('is-pending')).toBe(true);
    expect(mounted.proposals()).toHaveLength(1);
  });

  it('removes pending mark cleanly when declined', async () => {
    mounted = await mountBundle({ html: TTT_HTML, appJs: TTT_APP_JS, withOptimistic: true });
    mounted.sendState(0, makeBaseState());
    await flushPort();

    const cell0 = document.querySelector<HTMLButtonElement>('.cell[data-cell="0"]')!;
    const mark0 = cell0.querySelector<HTMLElement>('.mark')!;

    cell0.click();
    expect(cell0.classList.contains('is-pending')).toBe(true);
    await flushPort();

    const corrId = mounted.proposals()[0].correlationId!;
    mounted.sendApp('declined', corrId, { reason: 'user_declined' });
    await flushPort();

    expect(cell0.classList.contains('is-pending')).toBe(false);
    expect(mark0.textContent).toBe('');
    expect(document.getElementById('feedback')?.textContent).toContain('cancelled');
  });

  it('removes pending mark and restores saved board on late failure after accepted', async () => {
    mounted = await mountBundle({ html: TTT_HTML, appJs: TTT_APP_JS, withOptimistic: true });
    mounted.sendState(0, makeBaseState());
    await flushPort();

    const cell4 = document.querySelector<HTMLButtonElement>('.cell[data-cell="4"]')!;
    const mark4 = cell4.querySelector<HTMLElement>('.mark')!;

    cell4.click();
    await flushPort();
    const corrId = mounted.proposals()[0].correlationId!;

    mounted.sendApp('accepted', corrId);
    await flushPort();
    expect(cell4.classList.contains('is-pending')).toBe(true);

    // Late failure arrives after accepted for the same correlationId.
    mounted.sendApp('failed', corrId, { reason: 'cannot_answer' });
    await flushPort();

    expect(cell4.classList.contains('is-pending')).toBe(false);
    expect(mark4.classList.contains('is-pending-mark')).toBe(false);
    expect(mark4.textContent).toBe('');
    expect(document.getElementById('feedback')?.textContent).toContain('failed after acceptance');
    expect(document.getElementById('feedback')?.classList.contains('is-error')).toBe(true);
  });

  it('reconciles conflict/stale state to the saved board and explains what changed', async () => {
    mounted = await mountBundle({ html: TTT_HTML, appJs: TTT_APP_JS, withOptimistic: true });
    mounted.sendState(0, makeBaseState());
    await flushPort();

    const cell4 = document.querySelector<HTMLButtonElement>('.cell[data-cell="4"]')!;
    const mark4 = cell4.querySelector<HTMLElement>('.mark')!;

    cell4.click();
    await flushPort();
    const corrId = mounted.proposals()[0].correlationId!;
    mounted.sendApp('accepted', corrId);
    await flushPort();
    expect(cell4.classList.contains('is-pending')).toBe(true);

    // Another player took B2 (cell 4) with O first.
    mounted.sendState(
      1,
      makeBaseState({
        c4: 'O',
        turn: 'X',
        move_count: 1,
        history: 'O:B2',
      })
    );
    await flushPort();

    expect(cell4.classList.contains('is-pending')).toBe(false);
    expect(cell4.classList.contains('is-occupied')).toBe(true);
    expect(mark4.textContent).toBe('O');
    const feedback = document.getElementById('feedback')?.textContent ?? '';
    expect(feedback).toContain('B2');
    expect(feedback).toContain('O');
    expect(document.getElementById('feedback')?.classList.contains('is-error')).toBe(true);
  });

  it('rechecks saved state on uncertain outcome (timeout or remount) without replaying the move', async () => {
    const win = window as unknown as Record<string, unknown>;
    delete win.scionApp;
    delete win.scionOptimistic;

    // Unit-test uncertain outcome directly with fake timers and spy on propose + recheckState.
    vi.useFakeTimers();
    const proposeSpy = vi.fn().mockResolvedValue({ status: 'accepted', correlationId: 'req-1' });
    const recheckSpy = vi.fn().mockReturnValue({ state: makeBaseState(), revision: 0 });
    const events: Array<{ type: string; reason?: string }> = [];

    const fakeApp = {
      isReady: () => true,
      isReviewArmed: () => false,
      getState: () => makeBaseState(),
      getStateRevision: () => 0,
      onState: () => () => {},
      onSettlement: () => () => {},
      propose: proposeSpy,
    };

    // eslint-disable-next-line @typescript-eslint/no-implied-eval
    new Function(OPTIMISTIC_JS)();
    const createTracker = (
      win.scionOptimistic as {
        createTracker: (opts: Record<string, unknown>) => {
          submit: (spec: Record<string, unknown>) => Promise<unknown>;
          getPending: (key: string) => unknown;
          destroy: () => void;
        };
      }
    ).createTracker;

    const tracker = createTracker({
      app: fakeApp,
      timeoutMs: 500,
      recheckState: recheckSpy,
      onEvent: (ev: { type: string; reason?: string }) => events.push(ev),
    });

    await tracker.submit({
      key: 'cell:4',
      action: 'make_move',
      input: { cell: 4 },
      preview: { cell: 4, mark: 'X', coord: 'B2' },
      matchesState: () => 'pending',
    });

    expect(tracker.getPending('cell:4')).not.toBeNull();
    expect(proposeSpy).toHaveBeenCalledTimes(1);

    // Advance past timeout -> rechecks saved state, clears pending, NEVER replays propose().
    vi.advanceTimersByTime(500);
    expect(tracker.getPending('cell:4')).toBeNull();
    expect(recheckSpy).toHaveBeenCalledTimes(1);
    expect(proposeSpy).toHaveBeenCalledTimes(1);
    expect(events.some((e) => e.type === 'uncertain' && e.reason === 'timeout')).toBe(true);

    tracker.destroy();
    delete win.scionOptimistic;
  });

  it('rejects submit() immediately with invalid_spec when matchesState is missing or not a function', async () => {
    const win = window as unknown as Record<string, unknown>;
    delete win.scionApp;
    delete win.scionOptimistic;

    const proposeSpy = vi.fn();
    const fakeApp = {
      isReady: (): boolean => true,
      isReviewArmed: (): boolean => false,
      getState: (): Record<string, string | number | boolean> => makeBaseState(),
      getStateRevision: (): number => 0,
      onState: (): (() => void) => () => {},
      onSettlement: (): (() => void) => () => {},
      propose: proposeSpy,
    };

    // eslint-disable-next-line @typescript-eslint/no-implied-eval
    new Function(OPTIMISTIC_JS)();
    const createTracker = (
      win.scionOptimistic as {
        createTracker: (opts: Record<string, unknown>) => {
          submit: (spec: Record<string, unknown>) => Promise<{ status: string; reason?: string }>;
          getPending: (key: string) => unknown;
          destroy: () => void;
        };
      }
    ).createTracker;

    const tracker = createTracker({ app: fakeApp });

    const missingRes = await tracker.submit({
      key: 'cell:4',
      action: 'make_move',
      input: { cell: 4 },
      preview: { cell: 4, mark: 'X', coord: 'B2' },
    });
    expect(missingRes).toEqual({ status: 'failed', reason: 'invalid_spec' });
    expect(tracker.getPending('cell:4')).toBeNull();

    const nonFnRes = await tracker.submit({
      key: 'cell:4',
      action: 'make_move',
      input: { cell: 4 },
      preview: { cell: 4, mark: 'X', coord: 'B2' },
      matchesState: 'not-a-function',
    });
    expect(nonFnRes).toEqual({ status: 'failed', reason: 'invalid_spec' });
    expect(tracker.getPending('cell:4')).toBeNull();
    expect(proposeSpy).not.toHaveBeenCalled();

    tracker.destroy();
    delete win.scionOptimistic;
  });

  it('keeps apps that do not opt into scion-optimistic-helper.js completely unaffected', async () => {
    mounted = await mountBundle({
      html: LEGACY_TTT_HTML,
      appJs: LEGACY_TTT_APP_JS,
      withOptimistic: false,
    });
    mounted.sendState(0, makeBaseState());
    await flushPort();

    expect((window as unknown as Record<string, unknown>).scionOptimistic).toBeUndefined();

    const cell4 = document.querySelector<HTMLButtonElement>('.cell[data-cell="4"]')!;
    const mark4 = cell4.querySelector<HTMLElement>('.mark')!;

    cell4.click();
    await flushPort();

    // Non-optimistic app paints NO pending mark on click.
    expect(cell4.classList.contains('is-pending')).toBe(false);
    expect(mark4.textContent).toBe('');
    expect(mounted.proposals()).toHaveLength(1);

    const corrId = mounted.proposals()[0].correlationId!;
    mounted.sendApp('accepted', corrId);
    await flushPort();
    expect(mark4.textContent).toBe('');

    mounted.sendState(1, makeBaseState({ c4: 'X', turn: 'O', move_count: 1, history: 'X:B2' }));
    await flushPort();
    expect(mark4.textContent).toBe('X');
    expect(document.getElementById('turn-indicator')?.textContent).toBe('O');
  });
});
