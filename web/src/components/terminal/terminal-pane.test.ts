import { afterEach, beforeAll, beforeEach, describe, expect, it, vi, type Mock } from 'vitest';
import type { ScionTerminalPane } from './terminal-pane.js';
import { TerminalSessionRegistry } from '../../client/terminal-sessions.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { getPublicSettings, invalidatePublicSettings } from '../../client/server-feature-flags.js';
import { TERMINAL_PANE_DIALOG_OPEN_EVENT } from '../../client/terminal-workspace-events.js';
import { crumbTuples } from '../../test-utils/crumbs.js';
import type { ScionBreadcrumb } from '../shared/breadcrumb.js';

/**
 * The automatic reconnect after a 4503 close waits a full-jitter delay;
 * these pane tests expect it at once, so the registries draw a zero delay.
 */
const zeroJitter = { random: () => 0 };

const showToast = vi.fn();
vi.mock('../../utils/toast.js', () => ({ showToast }));

type MockBufferCell = {
  getChars: () => string;
  getFgColorMode: () => number;
  getFgColor: () => number;
  getBgColorMode: () => number;
  getBgColor: () => number;
  isBgDefault: () => boolean;
  isInverse: () => number;
};
type MockTerminal = Record<'dispose' | 'reset' | 'focus' | 'blur', ReturnType<typeof vi.fn>> & {
  cols: number;
  rows: number;
  element: HTMLElement | undefined;
  input: Mock<(data: string) => void>;
  modes: { applicationCursorKeysMode: boolean; mouseTrackingMode: string };
  textarea: HTMLTextAreaElement | undefined;
  buffer: {
    active: {
      type: 'normal' | 'alternate';
      viewportY: number;
      getLine: (y: number) => { getCell: (x: number) => MockBufferCell | undefined } | undefined;
      getNullCell: () => MockBufferCell;
    };
  };
  emitWriteParsed: () => void;
  setRow0: (
    text: string,
    options?: { bufferType?: 'normal' | 'alternate'; styledAt?: number; bgColor?: number }
  ) => void;
};
const terminal = vi.hoisted(() => ({
  instances: [] as MockTerminal[],
  /** When set, fit() resizes the latest terminal to this measured size. */
  fitSize: null as { cols: number; rows: number } | null,
}));
vi.mock('@xterm/xterm', () => ({
  Terminal: class {
    cols = 80;
    rows = 24;
    dispose = vi.fn();
    reset = vi.fn();
    write = vi.fn();
    focus = vi.fn();
    blur = vi.fn();
    refresh = vi.fn();
    parser = { registerOscHandler: vi.fn() };
    loadAddon = vi.fn();
    element: HTMLElement | undefined;
    modes = { applicationCursorKeysMode: false, mouseTrackingMode: 'none' };
    textarea: HTMLTextAreaElement | undefined = undefined;
    open = vi.fn((parent: HTMLElement): void => {
      this.element = document.createElement('div');
      parent.append(this.element);
    });
    dataHandlers: Array<(data: string) => void> = [];
    onData = vi.fn((handler: (data: string) => void) => {
      this.dataHandlers.push(handler);
    });
    // Like xterm's input(): fires onData as typed input would.
    input = vi.fn((data: string) => {
      for (const handler of this.dataHandlers) handler(data);
    });
    onBinary = vi.fn();
    writeParsedHandlers: Array<() => void> = [];
    onWriteParsed = vi.fn((handler: () => void) => {
      this.writeParsedHandlers.push(handler);
      return { dispose: vi.fn() };
    });
    emitWriteParsed = (): void => {
      for (const handler of this.writeParsedHandlers) handler();
    };
    private row0Cells: MockBufferCell[] = [];
    private bufferType: 'normal' | 'alternate' = 'alternate';
    buffer = {
      active: {
        get type(): 'normal' | 'alternate' {
          return this._owner.bufferType;
        },
        viewportY: 0,
        _owner: this,
        getLine: (y: number) =>
          y === 0
            ? {
                getCell: (x: number) =>
                  x >= 0 && x < this.cols
                    ? (this.row0Cells[x] ?? this.makePlainCell(' '))
                    : undefined,
              }
            : undefined,
        getNullCell: () => this.makePlainCell(''),
      },
    };
    private makePlainCell(ch: string): MockBufferCell {
      return {
        getChars: () => ch,
        getFgColorMode: () => 0,
        getFgColor: () => 0,
        getBgColorMode: () => 0,
        getBgColor: () => 0,
        isBgDefault: () => true,
        isInverse: () => 0,
      };
    }
    setRow0 = (
      text: string,
      options?: { bufferType?: 'normal' | 'alternate'; styledAt?: number; bgColor?: number }
    ): void => {
      this.bufferType = options?.bufferType ?? 'alternate';
      const styledAt = options?.styledAt;
      const bgColor = options?.bgColor ?? 3;
      this.row0Cells = Array.from({ length: this.cols }, (_, i) => {
        const ch = i < text.length ? text[i] : ' ';
        const styled = styledAt !== undefined && i >= styledAt;
        return styled
          ? {
              getChars: () => ch,
              getFgColorMode: () => 1,
              getFgColor: () => 0,
              getBgColorMode: () => 1,
              getBgColor: () => bgColor,
              isBgDefault: () => false,
              isInverse: () => 0,
            }
          : this.makePlainCell(ch);
      });
    };
    attachCustomKeyEventHandler = vi.fn();
    constructor() {
      terminal.instances.push(this);
    }
  },
}));
vi.mock('@xterm/addon-fit', () => ({
  FitAddon: class {
    fit = vi.fn(() => {
      const latest = terminal.instances.at(-1);
      if (terminal.fitSize && latest) Object.assign(latest, terminal.fitSize);
    });
  },
}));
vi.mock('@xterm/addon-web-links', () => ({ WebLinksAddon: class {} }));
vi.mock('@xterm/xterm/css/xterm.css?inline', () => ({ default: '' }));

class FakeSocket {
  static OPEN = 1;
  static instances: FakeSocket[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onclose: ((event: { code: number }) => void) | null = null;
  onmessage: ((event: { data: unknown }) => void) | null = null;
  send = vi.fn();
  close = vi.fn();
  constructor(readonly url = '') {
    FakeSocket.instances.push(this);
  }
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
  /**
   * A data frame is what actually confirms the stream is live, not bare
   * onopen. Simulates tmux's redraw on attach.
   */
  data(payload = '') {
    this.onmessage?.({ data: JSON.stringify({ type: 'data', data: btoa(payload) }) });
  }
}
class FakeEventSource extends EventTarget {
  static instances: FakeEventSource[] = [];
  onopen: (() => void) | null = null;
  constructor(readonly url: string) {
    super();
    FakeEventSource.instances.push(this);
  }
  close = vi.fn();
}
const agentId = '11111111-1111-4111-8111-111111111111';
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
let frames: FrameRequestCallback[];
let fetcher: ReturnType<typeof vi.fn<typeof fetch>>;
let page: ScionTerminalPane;
let registry: TerminalSessionRegistry;

beforeAll(async () => {
  await import('./terminal-pane.js');
});
beforeEach(() => {
  terminal.instances.length = 0;
  terminal.fitSize = null;
  FakeSocket.instances = [];
  FakeEventSource.instances = [];
  frames = [];
  vi.stubGlobal('WebSocket', FakeSocket);
  vi.stubGlobal('EventSource', FakeEventSource);
  vi.stubGlobal('requestAnimationFrame', (callback: FrameRequestCallback) => {
    frames.push(callback);
    return frames.length;
  });
  fetcher = vi.fn<typeof fetch>();
  fetcher.mockImplementation(() =>
    Promise.resolve(
      json({
        id: agentId,
        name: 'test',
        phase: 'running',
        exposedPorts: [3000, 3001, 3002, 3003].map((port) => ({ port })),
        _capabilities: { actions: ['read', 'attach', 'port_access'] },
      })
    )
  );
  vi.stubGlobal('fetch', fetcher);
  page = document.createElement('scion-terminal-pane');
  registry = new TerminalSessionRegistry(
    {
      hubUrl: window.location.origin,
      accountId: 'account-1',
    },
    zeroJitter
  );
  page.open(registry, agentId);
  vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get').mockReturnValue(800);
  vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockReturnValue(500);
});
afterEach(() => {
  page.dispose();
  page.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function mountToFrame() {
  document.body.append(page);
  // Wait for initTerminal to complete through its RAF push.
  // terminal.instances tracks mocked Terminal constructors; once length is 1,
  // initTerminal has set this.terminal and all synchronous operations through
  // the RAF push have completed (no async gaps between constructor and RAF).
  // Use >= 1 because reveal() may also push a RAF if it wins the race.
  await vi.waitFor(() => {
    expect(terminal.instances).toHaveLength(1);
    expect(frames.length).toBeGreaterThanOrEqual(1);
  });
}
async function mountConnected() {
  await mountToFrame();
  frames.shift()?.(0);
  await vi.waitFor(() => expect(FakeSocket.instances).toHaveLength(1));
  FakeSocket.instances[0].open();
  FakeSocket.instances[0].data(); // confirms the stream live
  await page.updateComplete;
}

describe('retained terminal pane', () => {
  it('keeps the same host and attach across hide, route changes and DOM remount', async () => {
    await mountConnected();
    const host = page.shadowRoot?.querySelector('.terminal-container');
    const session = page.session;
    const socket = FakeSocket.instances[0];
    socket.send.mockClear();
    page.setVisible(false);
    history.replaceState(null, '', '/dashboard');
    page.remove();
    expect(socket.close).not.toHaveBeenCalled();
    expect(terminal.instances[0].dispose).not.toHaveBeenCalled();
    document.body.append(page);
    page.setVisible(true);
    await page.updateComplete;
    expect(page.session).toBe(session);
    expect(page.shadowRoot?.querySelector('.terminal-container')).toBe(host);
    expect(FakeSocket.instances).toHaveLength(1);
    expect(socket.send).not.toHaveBeenCalled();
  });

  it('explicit close during initialization disposes once and cannot attach later', async () => {
    await mountToFrame();
    page.dispose();
    page.dispose();
    frames.shift()?.(0);
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(FakeSocket.instances).toHaveLength(0);
    expect(terminal.instances[0].dispose).toHaveBeenCalledTimes(1);
    expect(page.session?.state.connection).toBe('closed');
  });

  it('external session close releases resources and explicit close detaches once', async () => {
    await mountConnected();
    const socket = FakeSocket.instances[0];
    socket.send.mockClear();
    page.session?.close();
    page.dispose();
    expect(socket.send).toHaveBeenCalledExactlyOnceWith(
      JSON.stringify({ type: 'data', data: btoa('\x02d') })
    );
    expect(socket.close).toHaveBeenCalledTimes(1);
    expect(terminal.instances[0].dispose).toHaveBeenCalledTimes(1);
  });

  it('disposal removes an open ports dropdown document listener', async () => {
    await mountConnected();
    const added = vi.spyOn(document, 'addEventListener');
    const removed = vi.spyOn(document, 'removeEventListener');
    page.shadowRoot?.querySelector<HTMLButtonElement>('.port-dropdown-trigger')?.click();
    await new Promise((resolve) => setTimeout(resolve, 0));
    const close = added.mock.calls.find(([event]) => event === 'click')?.[1];
    expect(close).toBeDefined();
    page.dispose();
    expect(removed).toHaveBeenCalledWith('click', close);
  });

  it('requires explicit identity and prevents rebinding a session to another pane', () => {
    const registry = new TerminalSessionRegistry(
      {
        hubUrl: window.location.origin,
        accountId: 'test',
      },
      zeroJitter
    );
    const first = document.createElement('scion-terminal-pane');
    const second = document.createElement('scion-terminal-pane');
    const session = first.open(registry, agentId);
    expect(first.open(registry, agentId)).toBe(session);
    expect(() => second.open(registry, agentId)).toThrow('already has a pane');
    expect(second.agentId).toBe('');
    second.dispose();
    expect(session.state.connection).not.toBe('closed');
    expect(() => first.open(registry, '22222222-2222-4222-8222-222222222222')).toThrow(
      'cannot be rebound'
    );
    first.dispose();
    expect(() => first.open(registry, agentId)).toThrow('disposed');
  });
});

it('two panes share registry SSE and preserve metadata across transport notifications', async () => {
  await mountConnected();
  const otherId = '22222222-2222-4222-8222-222222222222';
  const other = document.createElement('scion-terminal-pane');
  fetcher.mockImplementation((url) =>
    Promise.resolve(
      json({
        id: requestUrl(url).includes(otherId) ? otherId : agentId,
        name: 'test',
        phase: 'running',
      })
    )
  );
  other.open(registry, otherId);
  document.body.append(other);
  try {
    await vi.waitFor(() => {
      frames.splice(0).forEach((frame) => frame(0));
      expect(FakeSocket.instances).toHaveLength(2);
    });
    expect(terminal.instances).toHaveLength(2);
    FakeSocket.instances.forEach((socket) => socket.open());
    expect(FakeEventSource.instances).toHaveLength(2);
    expect(FakeEventSource.instances[0].close).toHaveBeenCalledTimes(1);
    const source = FakeEventSource.instances[1];
    source.onopen?.();
    await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));
    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.status`,
          data: { phase: 'stopped' },
        }),
      })
    );
    page.session?.resize(90, 30);
    await page.updateComplete;
    expect(page.shadowRoot?.querySelector('scion-status-badge')?.getAttribute('status')).toBe(
      'stopped'
    );
    expect(other.shadowRoot?.querySelector('scion-status-badge')?.getAttribute('status')).toBe(
      'running'
    );
    page.setVisible(false);
    page.remove();
    expect(source.close).not.toHaveBeenCalled();
    other.dispose();
    page.dispose();
    expect(source.close).toHaveBeenCalledTimes(1);
    expect(registry.list()).toEqual([]);
  } finally {
    other.dispose();
    other.remove();
  }
});

describe('initially hidden pane waits for reveal before attaching', () => {
  /** Runs queued animation frames (and any they queue) and settles promises. */
  async function flushFrames(): Promise<void> {
    for (let i = 0; i < 10; i++) {
      await new Promise((resolve) => setTimeout(resolve, 0));
      await page.updateComplete;
      const pending = frames.splice(0);
      if (pending.length === 0) return;
      for (const callback of pending) callback(0);
    }
  }
  async function mountHidden(): Promise<void> {
    terminal.fitSize = { cols: 132, rows: 41 };
    page.setVisible(false);
    document.body.append(page);
    await vi.waitFor(() => expect(terminal.instances).toHaveLength(1));
    await flushFrames();
  }

  it('a hidden mount does not attach until it is revealed', async () => {
    await mountHidden();
    await new Promise((resolve) => setTimeout(resolve, 20));
    await flushFrames();
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('reveal attaches exactly once, at the measured size', async () => {
    await mountHidden();
    expect(FakeSocket.instances).toHaveLength(0);
    page.setVisible(true);
    await flushFrames();
    await vi.waitFor(() => expect(FakeSocket.instances).toHaveLength(1));
    // A second reveal must not attach again.
    page.setVisible(false);
    page.setVisible(true);
    await flushFrames();
    expect(FakeSocket.instances).toHaveLength(1);
    const url = new URL(FakeSocket.instances[0].url);
    expect(url.searchParams.get('cols')).toBe('132');
    expect(url.searchParams.get('rows')).toBe('41');
  });

  it('close before reveal never attaches, even if reveal or layout readiness follows', async () => {
    const observers: Array<{
      observe: ReturnType<typeof vi.fn>;
      disconnect: ReturnType<typeof vi.fn>;
    }> = [];
    vi.stubGlobal(
      'ResizeObserver',
      class {
        observe = vi.fn();
        unobserve = vi.fn();
        disconnect = vi.fn();
        constructor() {
          observers.push(this);
        }
      }
    );
    await mountHidden();
    expect(observers).toHaveLength(1);
    expect(observers[0].observe).toHaveBeenCalledTimes(1);
    expect(observers[0].disconnect).not.toHaveBeenCalled();
    page.dispose();
    await flushFrames();
    expect(page.session?.state.connection).toBe('closed');
    expect(terminal.instances[0].dispose).toHaveBeenCalledTimes(1);
    // The wait's ResizeObserver is released, so a late resize cannot resume it.
    expect(observers[0].disconnect).toHaveBeenCalledTimes(1);
    // The wait's layout callback was cleared, so nothing can resume it.
    expect((page as unknown as { layoutReady: unknown }).layoutReady).toBeNull();
    page.setVisible(true);
    await flushFrames();
    await new Promise((resolve) => setTimeout(resolve, 20));
    await flushFrames();
    expect(FakeSocket.instances).toHaveLength(0);
  });
});

describe('hidden pane interaction isolation (P1.8)', () => {
  it('setVisible(false) blurs terminal, cancels pending resize and removes window drag prevention', async () => {
    await mountConnected();
    const xt = terminal.instances[0];
    expect(xt.blur).not.toHaveBeenCalled();
    // Verify window drag handlers are installed when visible
    const addSpy = vi.spyOn(window, 'addEventListener');
    const removeSpy = vi.spyOn(window, 'removeEventListener');
    page.setVisible(false);
    expect(xt.blur).toHaveBeenCalled();
    // Window drag prevention removed when hidden
    expect(removeSpy).toHaveBeenCalledWith('dragover', expect.any(Function));
    expect(removeSpy).toHaveBeenCalledWith('drop', expect.any(Function));
    // setVisible(true) reinstalls them
    page.setVisible(true);
    expect(addSpy).toHaveBeenCalledWith('dragover', expect.any(Function));
    expect(addSpy).toHaveBeenCalledWith('drop', expect.any(Function));
  });

  it('hidden pane does not auto-focus on late socket connect', async () => {
    await mountToFrame();
    frames.shift()?.(0);
    await vi.waitFor(() => expect(FakeSocket.instances).toHaveLength(1));
    // Hide before socket opens
    page.setVisible(false);
    const xt = terminal.instances[0];
    xt.focus.mockClear();
    FakeSocket.instances[0].open();
    FakeSocket.instances[0].data();
    await page.updateComplete;
    // Terminal should NOT have been focused since pane is hidden
    expect(xt.focus).not.toHaveBeenCalled();
  });

  it('window drag prevention is not installed when pane starts hidden', () => {
    const pane2 = document.createElement('scion-terminal-pane');
    const reg2 = new TerminalSessionRegistry(
      {
        hubUrl: window.location.origin,
        accountId: 'test-hidden',
      },
      zeroJitter
    );
    pane2.setVisible(false);
    const addSpy = vi.spyOn(window, 'addEventListener');
    document.body.append(pane2);
    const dragOverCalls = addSpy.mock.calls.filter(([event]) => event === 'dragover');
    expect(dragOverCalls).toHaveLength(0);
    pane2.open(reg2, '33333333-3333-4333-8333-333333333333');
    pane2.dispose();
    pane2.remove();
  });
});

describe('OSC 0 window-state tracking (F1 fix)', () => {
  // Retrieve an OSC handler registered on the mock terminal by OSC number.
  function getOscHandler(oscId: number): ((data: string) => boolean) | undefined {
    const xt = terminal.instances[0] as unknown as {
      parser: { registerOscHandler: ReturnType<typeof vi.fn> };
    };
    const call = xt.parser.registerOscHandler.mock.calls.find((c: unknown[]) => c[0] === oscId);
    return call?.[1] as ((data: string) => boolean) | undefined;
  }

  it('OSC 0 "agent" sets activeWindow to agent', async () => {
    await mountConnected();
    const handler = getOscHandler(0);
    expect(handler).toBeDefined();
    handler!('agent');
    expect((page as unknown as { activeWindow: string }).activeWindow).toBe('agent');
  });

  it('OSC 0 "shell" sets activeWindow to shell', async () => {
    await mountConnected();
    const handler = getOscHandler(0);
    expect(handler).toBeDefined();
    handler!('shell');
    expect((page as unknown as { activeWindow: string }).activeWindow).toBe('shell');
  });

  it('OSC 0 with unknown value does not change activeWindow', async () => {
    await mountConnected();
    const handler = getOscHandler(0);
    expect(handler).toBeDefined();
    // Set a known baseline via OSC 7337
    const osc7337 = getOscHandler(7337)!;
    osc7337('tmuxwindow=shell');
    expect((page as unknown as { activeWindow: string }).activeWindow).toBe('shell');
    // Unknown values should be ignored
    handler!('bash');
    expect((page as unknown as { activeWindow: string }).activeWindow).toBe('shell');
    handler!('');
    expect((page as unknown as { activeWindow: string }).activeWindow).toBe('shell');
  });

  it('OSC 0 overrides OSC 7337 — last value wins', async () => {
    await mountConnected();
    const osc7337 = getOscHandler(7337)!;
    const osc0 = getOscHandler(0)!;
    // OSC 7337 sets agent
    osc7337('tmuxwindow=agent');
    expect((page as unknown as { activeWindow: string }).activeWindow).toBe('agent');
    // OSC 0 overrides to shell
    osc0('shell');
    expect((page as unknown as { activeWindow: string }).activeWindow).toBe('shell');
  });

  it('OSC 7337 still works as initial state fallback', async () => {
    await mountConnected();
    const osc7337 = getOscHandler(7337)!;
    osc7337('tmuxwindow=shell');
    expect((page as unknown as { activeWindow: string }).activeWindow).toBe('shell');
  });
});

it('a stopping agent shows a non-fatal "Agent is stopping…" notice; running, stopped and deleted clear it (ptone/scion#2483 C#11)', async () => {
  await mountConnected();
  const source = FakeEventSource.instances[FakeEventSource.instances.length - 1];
  source.onopen?.();
  await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));
  const notice = (): HTMLElement =>
    page.shadowRoot!.querySelector<HTMLElement>('.stopping-notice[role="status"]')!;
  const send = (subject: string, data: unknown): void => {
    source.dispatchEvent(new MessageEvent('update', { data: JSON.stringify({ subject, data }) }));
  };
  await page.updateComplete;
  // The live region exists before any text arrives (screen readers only
  // announce changes inside a region that is already there).
  const region = notice();
  expect(region.textContent?.trim()).toBe('');
  expect(region.classList.contains('idle')).toBe(true);

  send(`agent.${agentId}.status`, { phase: 'stopping' });
  await page.updateComplete;
  expect(notice()).toBe(region);
  expect(region.textContent?.trim()).toBe('Agent is stopping…');
  expect(region.classList.contains('idle')).toBe(false);
  expect(page.session?.state.connection).toBe('connected'); // no teardown
  expect(FakeSocket.instances[0].close).not.toHaveBeenCalled();

  send(`agent.${agentId}.status`, { phase: 'running' });
  await page.updateComplete;
  expect(region.textContent?.trim()).toBe('');
  expect(page.session?.state.connection).toBe('connected');

  send(`agent.${agentId}.status`, { phase: 'stopping' });
  await page.updateComplete;
  expect(region.textContent?.trim()).toBe('Agent is stopping…');
  send(`agent.${agentId}.status`, { phase: 'stopped' });
  await page.updateComplete;
  expect(region.textContent?.trim()).toBe('');

  send(`agent.${agentId}.status`, { phase: 'stopping' });
  await page.updateComplete;
  expect(region.textContent?.trim()).toBe('Agent is stopping…');
  send(`agent.${agentId}.deleted`, {});
  await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('deleted'));
  await page.updateComplete;
  expect(region.textContent?.trim()).toBe('');
});

it('a failed metadata snapshot does not remove the independently authorized terminal host', async () => {
  page.dispose();
  FakeEventSource.instances = [];
  page = document.createElement('scion-terminal-pane');
  registry = new TerminalSessionRegistry(
    {
      hubUrl: window.location.origin,
      accountId: 'account-1',
    },
    zeroJitter
  );
  let resolve!: (response: Response) => void;
  const gate = new Promise<Response>((r) => {
    resolve = r;
  });
  fetcher.mockReturnValueOnce(gate).mockResolvedValueOnce(json({}, 503));
  page.open(registry, agentId);
  document.body.append(page);
  await vi.waitFor(() => expect(FakeEventSource.instances).toHaveLength(1));
  FakeEventSource.instances[0].onopen?.();
  await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('unavailable'));
  resolve(json({ id: agentId, name: 'test', phase: 'running' }));
  await vi.waitFor(() => {
    frames.splice(0).forEach((frame) => frame(0));
    expect(FakeSocket.instances).toHaveLength(1);
  });
  expect(page.shadowRoot?.querySelector('.terminal-container')).not.toBeNull();
  expect(page.shadowRoot?.textContent).toContain('metadata unavailable');
});

describe('initial-load preflight refusal', () => {
  it.each([
    [
      'denied (403)',
      403,
      { error: { code: 'forbidden', message: 'denied' } },
      'You do not have permission to attach to this agent.',
    ],
    [
      'no path (503 runtime_attach_unsupported)',
      503,
      { error: { code: 'runtime_attach_unsupported', message: 'No path to the terminal' } },
      'No path to the terminal',
    ],
  ] as const)(
    '%s shows the error state with an enabled Retry button',
    async (_name, status, body, text) => {
      page.dispose();
      page = document.createElement('scion-terminal-pane');
      registry = new TerminalSessionRegistry(
        {
          hubUrl: window.location.origin,
          accountId: 'account-refusal',
        },
        zeroJitter
      );
      // Answer by URL, so the order of the agent, metadata and preflight
      // requests does not matter.
      fetcher.mockImplementation((input) => {
        if (requestUrl(input).endsWith('/pty')) return Promise.resolve(json(body, status));
        return Promise.resolve(json({ id: agentId, name: 'test', phase: 'running' }));
      });
      page.open(registry, agentId);
      document.body.append(page);

      await vi.waitFor(() => expect(page.shadowRoot?.querySelector('.error-state')).not.toBeNull());
      await page.updateComplete;
      const errorState = page.shadowRoot!.querySelector('.error-state')!;
      expect(errorState.textContent).toContain(text);
      const retry = errorState.querySelector('button')!;
      expect(retry.disabled).toBe(false);
      expect(retry.textContent?.trim()).toBe('Retry');
      expect(page.session?.reconnecting).toBe(false);
      expect(FakeSocket.instances).toHaveLength(0);
    }
  );
});

describe('bind-after-mount still arms frontmost', () => {
  it('a pane mounted before open() still auto-reconnects on a retriable close', async () => {
    const registry2 = new TerminalSessionRegistry(
      {
        hubUrl: window.location.origin,
        accountId: 'account-r3',
      },
      zeroJitter
    );
    const page2 = document.createElement('scion-terminal-pane');
    // connectedCallback runs with no session bound yet: mount the shell,
    // then open().
    document.body.append(page2);
    try {
      page2.open(registry2, agentId);
      await vi.waitFor(() => {
        frames.splice(0).forEach((frame) => frame(0));
        expect(FakeSocket.instances.length).toBeGreaterThanOrEqual(1);
      });
      const socket = FakeSocket.instances[FakeSocket.instances.length - 1];
      socket.open();
      socket.data(); // confirms the stream live before the drop below
      await page2.updateComplete;
      const session = page2.session!;
      socket.readyState = 3;
      socket.onclose?.({ code: 1006 });
      // Without binding frontmost state on this path, it would stay false
      // forever, and this session would never attempt again without an
      // explicit visibility event.
      expect(session.reconnecting).toBe(true);
    } finally {
      page2.dispose();
      page2.remove();
    }
  });
});

// Ported from the deleted legacy page adapter tests (ptone/scion#4917): they
// exercised the pane through pages/terminal.ts, and now drive it directly.
describe('reconnect and metadata through the pane', () => {
  it('reconnect keeps the old terminal on denial and resets only after a new socket opens', async () => {
    await mountConnected();
    const socket = FakeSocket.instances[0];
    socket.readyState = 3;
    // The pane is frontmost, so a retriable close attempts automatically;
    // the denial has to be queued before the close fires.
    fetcher
      .mockResolvedValueOnce(json({ id: agentId, name: 'test', phase: 'running' }))
      .mockResolvedValueOnce(json({}, 403));
    socket.onclose?.({ code: 1006 });
    await vi.waitFor(() => expect(page.shadowRoot?.textContent).toContain('permission'));
    expect(terminal.instances[0].dispose).not.toHaveBeenCalled();
    expect(terminal.instances[0].reset).not.toHaveBeenCalled();

    // The automatic attempt failed (403 is terminal, not retriable), which
    // blocks further auto-attempts, so a manual click is required.
    fetcher.mockResolvedValue(json({ id: agentId, name: 'test', phase: 'running' }));
    page.shadowRoot?.querySelector<HTMLButtonElement>('.reconnect-btn')?.click();
    await vi.waitFor(() => expect(FakeSocket.instances).toHaveLength(2));
    expect(terminal.instances[0].reset).not.toHaveBeenCalled();
    FakeSocket.instances[1].open();
    FakeSocket.instances[1].data(); // confirms the reconnect attempt live
    expect(terminal.instances[0].reset).toHaveBeenCalledTimes(1);
    expect(terminal.instances).toHaveLength(1);
  });

  it('connection notifications do not overwrite metadata refreshed by pane controls', async () => {
    await mountConnected();
    FakeEventSource.instances[0].onopen?.();
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(3));
    const controls = page as unknown as { refreshAgentData(): Promise<void>; sendResize(): void };
    fetcher.mockResolvedValueOnce(json({ id: agentId, name: 'test', phase: 'stopped' }));
    await controls.refreshAgentData();
    controls.sendResize();
    await page.updateComplete;
    expect(page.shadowRoot?.querySelector('scion-status-badge')?.getAttribute('status')).toBe(
      'stopped'
    );
  });
});

describe('document visibilitychange feeds frontmost', () => {
  afterEach(() => {
    Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
  });

  it('a hidden document suppresses auto-reconnect; becoming visible triggers it', async () => {
    await mountConnected();
    const session = page.session!;
    Object.defineProperty(document, 'visibilityState', { value: 'hidden', configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));

    FakeSocket.instances[0].readyState = 3;
    FakeSocket.instances[0].onclose?.({ code: 1006 });
    expect(session.reconnecting).toBe(false);
    expect(FakeSocket.instances).toHaveLength(1);

    Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
    expect(session.reconnecting).toBe(true);
  });

  it('removes the visibilitychange listener on disconnectedCallback', async () => {
    await mountConnected();
    const removed = vi.spyOn(document, 'removeEventListener');
    page.remove();
    expect(removed).toHaveBeenCalledWith('visibilitychange', expect.any(Function));
  });
});

describe('overlay strings', () => {
  it('shows RECONNECTING... with a spinner from the 4503 close, before the redial', async () => {
    await mountConnected();
    FakeSocket.instances[0].readyState = 3;
    FakeSocket.instances[0].onclose?.({ code: 4503 });
    await page.updateComplete;
    // Shown immediately after the close, before the jitter timer (a
    // macrotask, even at zero delay) has fired: nothing is redialed yet.
    expect(FakeSocket.instances).toHaveLength(1);
    expect(page.shadowRoot?.textContent).toContain('RECONNECTING...');
    expect(page.shadowRoot?.querySelector('.disconnected-overlay sl-spinner')).toBeTruthy();
  });

  // Pins the intended derivation, not a regression guard.
  // `applySessionState` only runs on session update(), and `pending` clears
  // in `finally` without one, so the pane's last-seen `reconnecting` value
  // never actually goes stale under today's code — nothing else notifies
  // while `connecting` (resize/sendData are gated on `connected`, and pongs
  // don't notify either). This assertion therefore cannot fail if `attempting`
  // is reverted to derive from `session.reconnecting`; keeping the
  // connection-based derivation is still correct defensively.
  it('shows RECONNECTING... while still waiting for the handshake, after session.reconnecting has cleared', async () => {
    await mountConnected();
    FakeSocket.instances[0].readyState = 3;
    FakeSocket.instances[0].onclose?.({ code: 4503 }); // triggers the automatic attempt
    await vi.waitFor(() => expect(FakeSocket.instances).toHaveLength(2));
    // The reconnect socket now exists (connection === 'connecting'), but it
    // has not opened yet, and `pending` (session.reconnecting) has already
    // cleared, well before the handshake finishes.
    await vi.waitFor(() => expect(page.session?.reconnecting).toBe(false));
    await page.updateComplete;
    expect(page.shadowRoot?.textContent).toContain('RECONNECTING...');
    expect(page.shadowRoot?.querySelector('.disconnected-overlay sl-spinner')).toBeTruthy();
  });

  it('a 4503 close then a no-path answer ends on ATTACH NOT SUPPORTED, with no spinner', async () => {
    await mountConnected();
    const noPath = {
      error: { code: 'runtime_attach_unsupported', message: 'No path to the terminal' },
    };
    fetcher
      .mockResolvedValueOnce(json({ id: agentId, name: 'test', phase: 'running' }))
      .mockResolvedValueOnce(json(noPath, 503));
    FakeSocket.instances[0].readyState = 3;
    FakeSocket.instances[0].onclose?.({ code: 4503 });
    await vi.waitFor(() => expect(page.shadowRoot?.textContent).toContain('ATTACH NOT SUPPORTED'));
    await page.updateComplete;
    expect(page.shadowRoot?.textContent).not.toContain('RECONNECTING...');
    expect(page.shadowRoot?.querySelector('.disconnected-overlay sl-spinner')).toBeNull();
    expect(page.shadowRoot?.textContent).toContain('No path to the terminal');
    expect(FakeSocket.instances).toHaveLength(1);
  });

  it('shows the exact copy, pinned rather than matched as a substring, once an automatic attempt fails', async () => {
    await mountConnected();
    FakeSocket.instances[0].readyState = 3;
    FakeSocket.instances[0].onclose?.({ code: 4503 }); // frontmost: one automatic attempt
    await vi.waitFor(() => expect(FakeSocket.instances).toHaveLength(2));
    FakeSocket.instances[1].readyState = 3;
    FakeSocket.instances[1].onclose?.({ code: 4503 }); // that attempt also fails
    await page.updateComplete;
    // toBe (not toContain), so a stray trailing period fails.
    expect(page.shadowRoot?.querySelector('.overlay-detail')?.textContent?.trim()).toBe(
      'Automatic reconnection failed, try manually reconnecting later'
    );
  });

  it('shows the exact neutral copy, pinned rather than matched as a substring, after a failed manual reconnect', async () => {
    await mountConnected();
    FakeSocket.instances[0].readyState = 3;
    FakeSocket.instances[0].onclose?.({ code: 1000 }); // detached: terminal, no auto attempt
    await page.updateComplete;
    fetcher
      .mockResolvedValueOnce(json({ id: agentId, name: 'test', phase: 'running' }))
      .mockResolvedValueOnce(json({}, 503));
    page.shadowRoot?.querySelector<HTMLButtonElement>('.overlay-reconnect')?.click();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('.overlay-detail')?.textContent?.trim()).toBe(
        'Reconnection failed, try manually reconnecting later'
      );
    });
    expect(FakeSocket.instances).toHaveLength(1); // preflight failed before a new socket
  });
});

// The pane chrome (toolbar, buttons, dialogs, loading/error states) must
// follow the app theme; only the terminal viewport and the overlays drawn on
// it may pin a literal (dark) palette. This is a denylist over every rule, so
// new chrome rules are covered without updating a selector list.
// See miller79/scion#133.
describe('theme', () => {
  let TERMINAL_BACKGROUND = '';
  beforeAll(async () => {
    ({ TERMINAL_BACKGROUND } = await import('./terminal-pane.js'));
  });
  // A viewport selector must end the class name exactly (so, for example,
  // .terminal-wrapper-foo is not exempt).
  const VIEWPORT =
    /^\.(terminal-wrapper|terminal-container|disconnected-overlay|idle-overlay|drop-overlay)(?=[\s.:#[>+~]|$)/;
  // Colour-bearing properties, including shadows and every custom property
  // (for example --sl-panel-background-color or --indicator-color); custom
  // properties with non-colour values never match LITERAL_COLOR.
  const COLOR_PROPS =
    /^(color|background(-color)?|border(-(top|right|bottom|left))?(-color)?|outline(-color)?|fill|stroke|box-shadow|text-shadow|--[\w-]+)$/;
  const LITERAL_COLOR = /#[0-9a-f]{3,8}\b|\b(rgba?|hsla?)\(|\b(white|black)\b/i;
  // var(--scion-x) and var(--scion-x, <fallback>), including one level of
  // nested parentheses in the fallback (for example rgba(...)).
  const SCION_VAR = /var\(\s*--scion-[\w-]+\s*(?:,(?:[^()]|\([^()]*\))*)?\)/g;

  /** Leaf style rules from Lit cssText, skipping @keyframes contents. */
  function styleRules(cssText: string): Array<{ selector: string; body: string }> {
    const rules: Array<{ selector: string; body: string }> = [];
    const stack: string[] = [];
    let buf = '';
    for (const ch of cssText.replace(/\/\*[\s\S]*?\*\//g, '')) {
      if (ch === '{') {
        stack.push(buf.trim());
        buf = '';
      } else if (ch === '}') {
        const selector = stack.pop() ?? '';
        if (!selector.startsWith('@') && !stack.some((s) => s.startsWith('@keyframes'))) {
          rules.push({ selector, body: buf });
        }
        buf = '';
      } else {
        buf += ch;
      }
    }
    return rules;
  }

  function paneStyles(): string {
    const ctor = customElements.get('scion-terminal-pane') as unknown as {
      styles: { cssText: string };
    };
    return ctor.styles.cssText;
  }

  it('uses only --scion-* tokens for colours outside the terminal viewport', () => {
    const rules = styleRules(paneStyles());
    expect(rules.length).toBeGreaterThan(20);
    const offenders: string[] = [];
    for (const { selector, body } of rules) {
      const parts = selector.split(',').map((p) => p.trim());
      if (parts.every((p) => VIEWPORT.test(p))) continue;
      for (const decl of body.split(';')) {
        const idx = decl.indexOf(':');
        if (idx < 0) continue;
        const prop = decl.slice(0, idx).trim();
        const value = decl.slice(idx + 1).trim();
        if (!COLOR_PROPS.test(prop)) continue;
        if (LITERAL_COLOR.test(value.replace(SCION_VAR, ''))) {
          offenders.push(`${selector} { ${prop}: ${value} }`);
        }
      }
    }
    expect(offenders).toEqual([]);
  });

  it('themes the host and keeps the viewport on the xterm background', () => {
    const rules = styleRules(paneStyles());
    const host = rules.find((r) => r.selector === ':host')?.body ?? '';
    expect(host).toMatch(/background:\s*var\(--scion-surface\b/);
    expect(host).toMatch(/(^|;)\s*color:\s*var\(--scion-text\b/);
    const wrapper = rules.find((r) => r.selector === '.terminal-wrapper')?.body ?? '';
    const bg = /(^|;)\s*background:\s*([^;]+)/.exec(wrapper)?.[2].trim();
    expect(bg?.toLowerCase()).toBe(TERMINAL_BACKGROUND.toLowerCase());
  });

  // The colour denylist cannot see a control with no rule at all: an
  // unstyled <button> falls back to the browser's native palette in both
  // themes (GoogleCloudPlatform/scion#2011 review). Every chrome button must
  // be matched by at least one static style rule.
  it('styles every chrome button outside the terminal viewport, in every render branch', async () => {
    // Base selectors: a button must have a rule that applies at rest, so
    // interaction-state rules (:hover, :focus, :active, :disabled) do not
    // count. Remaining structural pseudo-classes (:first-child, ...) are
    // stripped, and :host rules are skipped (not matchable from inside).
    const selectors = styleRules(paneStyles())
      .flatMap((r) => r.selector.split(','))
      .map((p) => p.trim())
      .filter((p) => p && !p.startsWith(':'))
      .filter((p) => !/:(hover|focus|focus-visible|focus-within|active|disabled)\b/.test(p))
      .map((p) => p.replace(/:[\w-]+(\([^)]*\))?/g, '').trim())
      .filter(Boolean);
    const seen = new Set<string>();
    const unstyled: string[] = [];
    const collect = async () => {
      await page.updateComplete;
      for (const b of Array.from(page.shadowRoot!.querySelectorAll<HTMLElement>('button'))) {
        if (b.closest('.terminal-wrapper')) continue;
        const label = b.className || `${b.parentElement?.className ?? ''} > button`;
        seen.add(label.trim());
        if (!selectors.some((sel) => b.matches(sel))) unstyled.push(b.outerHTML.slice(0, 80));
      }
    };
    const pane = page as unknown as {
      error: string | null;
      metadataError: string | null;
      projectId: string;
      agent: Record<string, unknown> | null;
      terminal: unknown;
    };

    // 1. Connected, with every optional toolbar control and the metadata
    //    banner: toggles, graph action, capture auth, ports, metadata retry.
    await mountConnected();
    pane.projectId = 'project-1';
    pane.agent = {
      ...(pane.agent ?? {}),
      id: agentId,
      phase: 'running',
      harnessAuth: 'none',
      resolvedHarness: 'claude',
    };
    pane.error = 'metadata unavailable';
    pane.metadataError = 'metadata unavailable';
    await collect();

    // 2. Disconnected (detached): the toolbar Reconnect button.
    FakeSocket.instances[0].readyState = 3;
    FakeSocket.instances[0].onclose?.({ code: 1000 });
    await collect();

    // 3. The session-error branch (no terminal host): the error-state Retry.
    const realSession = page.session!;
    Object.defineProperty(page, 'session', {
      configurable: true,
      get: () => ({ ...realSession, state: { ...realSession.state, error: 'boom' } }),
    });
    const realTerminal = pane.terminal;
    pane.terminal = null;
    page.requestUpdate();
    await collect();
    pane.terminal = realTerminal;
    delete (page as unknown as { session?: unknown }).session;

    // The 10 chrome buttons across the three branches (the inactive window
    // toggle has no class, so it is labelled by its parent).
    expect([...seen].sort()).toEqual([
      'active',
      'capture-auth-btn',
      'error-state-actions > button',
      'metadata-retry',
      'pane-action-btn',
      'pane-action-btn toolbar-overflow-btn',
      'port-dropdown-trigger',
      'reconnect-btn',
      'selection-hint-dismiss',
      'toggle-group > button',
    ]);
    expect(unstyled).toEqual([]);
  });

  // Inline style attributes are not in static styles, so check the rendered
  // chrome too, with the metadata error banner (the one conditional
  // strip outside the viewport) showing.
  it('renders no literal colours in inline styles outside the terminal viewport', async () => {
    await mountConnected();
    const state = page as unknown as { error: string | null; metadataError: string | null };
    state.error = 'metadata unavailable';
    state.metadataError = 'metadata unavailable';
    await page.updateComplete;
    const root = page.shadowRoot!;
    expect(root.querySelector('.error-banner')).not.toBeNull();
    const offenders = Array.from(root.querySelectorAll<HTMLElement>('[style]'))
      .filter((el) => !el.closest('.terminal-wrapper'))
      .map((el) => el.getAttribute('style') ?? '')
      .filter((style) => LITERAL_COLOR.test(style.replace(SCION_VAR, '')));
    expect(offenders).toEqual([]);
  });
});

describe('Capture Auth scope dialog (design ptone/scion#2291 §7)', () => {
  const noAuthAgent = {
    id: agentId,
    name: 'test',
    phase: 'running',
    harnessAuth: 'none',
    resolvedHarness: 'claude',
  };

  /** Makes showCaptureAuth true without going through the metadata registry's fetch. */
  async function makeCaptureEligible() {
    await mountToFrame();
    (page as unknown as { agent: unknown }).agent = noAuthAgent;
    await page.updateComplete;
  }

  function captureAuthButton(): HTMLButtonElement | null {
    return page.shadowRoot?.querySelector<HTMLButtonElement>('.capture-auth-btn') ?? null;
  }

  function scopeDialog(): HTMLElement | null {
    return (
      page.shadowRoot?.querySelector<HTMLElement>(
        'sl-dialog[label="Capture Auth — Choose Scope"]'
      ) ?? null
    );
  }

  function radio(value: 'project' | 'user'): HTMLElement | null {
    return scopeDialog()?.querySelector<HTMLElement>(`sl-radio[value="${value}"]`) ?? null;
  }

  async function openDialog() {
    captureAuthButton()!.click();
    await vi.waitFor(() => expect(scopeDialog()).not.toBeNull());
    await vi.waitFor(() => {
      const state = page as unknown as { captureAuthSettingsLoading: boolean };
      expect(state.captureAuthSettingsLoading).toBe(false);
    });
    await page.updateComplete;
  }

  function clickCapture() {
    scopeDialog()
      ?.querySelector<HTMLElement>('sl-button[variant="primary"]')
      ?.dispatchEvent(new Event('click', { bubbles: true, composed: true }));
  }

  beforeEach(() => {
    showToast.mockClear();
    // The settings are cached per page load (ptone/scion#5311); each test
    // starts as a fresh page.
    invalidatePublicSettings();
  });

  // Design §10 test 6: setting off — both radios enabled, default is
  // project, and exec sends --scope project.
  it('setting off: both radios enabled, default project, exec sends --scope project', async () => {
    await makeCaptureEligible();
    let execBody: { command: string[] } | null = null;
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        return Promise.resolve(json({ agentSecretsUserScopeOnly: false }));
      }
      if (path.includes('/exec')) {
        return Promise.resolve(json({ output: '', exitCode: 0 }));
      }
      return Promise.resolve(json(noAuthAgent));
    });

    await openDialog();

    expect(radio('project')?.hasAttribute('disabled')).toBe(false);
    expect(radio('user')?.hasAttribute('disabled')).toBe(false);
    expect((page as unknown as { captureAuthSelectedScope: string }).captureAuthSelectedScope).toBe(
      'project'
    );
    const helpText = (scopeDialog()?.querySelector('.capture-scope-help')?.textContent ?? '')
      .replace(/\s+/g, ' ')
      .trim();
    expect(helpText).toContain('Project scope shares your captured credential');
    expect(helpText).toContain('agents started by other users');
    expect(helpText).toContain("harness provider's terms");
    expect(helpText).toContain('Choose Profile secret for personal credentials');

    fetcher.mockImplementation((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/exec')) {
        execBody = JSON.parse(init!.body as string) as { command: string[] };
        return Promise.resolve(json({ output: '', exitCode: 0 }));
      }
      return Promise.resolve(json(noAuthAgent));
    });
    clickCapture();
    await vi.waitFor(() => expect(execBody).not.toBeNull());
    expect(execBody!.command).toContain('--scope');
    expect(execBody!.command[execBody!.command.indexOf('--scope') + 1]).toBe('project');
  });

  // Design §10 test 7: setting on — Project disabled with helper text, the
  // selection is forced to user even if project was selected before, and
  // exec sends --scope user.
  it('setting on: Project disabled with helper text, selection forced to user, exec sends --scope user', async () => {
    await makeCaptureEligible();
    (page as unknown as { captureAuthSelectedScope: string }).captureAuthSelectedScope = 'project';
    let execBody: { command: string[] } | null = null;
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        return Promise.resolve(json({ agentSecretsUserScopeOnly: true }));
      }
      if (path.includes('/exec')) {
        return Promise.resolve(json({ output: '', exitCode: 0 }));
      }
      return Promise.resolve(json(noAuthAgent));
    });

    await openDialog();

    expect(radio('project')?.hasAttribute('disabled')).toBe(true);
    expect(radio('user')?.hasAttribute('disabled')).toBe(false);
    expect((page as unknown as { captureAuthSelectedScope: string }).captureAuthSelectedScope).toBe(
      'user'
    );
    expect(scopeDialog()?.textContent ?? '').toContain(
      'Disabled by your hub administrator: captured credentials can only be stored in'
    );

    fetcher.mockImplementation((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/exec')) {
        execBody = JSON.parse(init!.body as string) as { command: string[] };
        return Promise.resolve(json({ output: '', exitCode: 0 }));
      }
      return Promise.resolve(json(noAuthAgent));
    });
    clickCapture();
    await vi.waitFor(() => expect(execBody).not.toBeNull());
    expect(execBody!.command[execBody!.command.indexOf('--scope') + 1]).toBe('user');
  });

  // Design §10 test 8: the settings fetch fails — the dialog shows today's
  // (unrestricted) state, failing open. The server still enforces.
  it('settings fetch fails: dialog shows unrestricted state (fail open)', async () => {
    await makeCaptureEligible();
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        return Promise.resolve(new Response('', { status: 500 }));
      }
      return Promise.resolve(json(noAuthAgent));
    });

    await openDialog();

    expect(radio('project')?.hasAttribute('disabled')).toBe(false);
    expect(radio('user')?.hasAttribute('disabled')).toBe(false);
    expect((page as unknown as { captureAuthSelectedScope: string }).captureAuthSelectedScope).toBe(
      'project'
    );
    const helpText = (scopeDialog()?.querySelector('.capture-scope-help')?.textContent ?? '')
      .replace(/\s+/g, ' ')
      .trim();
    expect(helpText).toContain('Project scope shares your captured credential');
    expect(helpText).toContain('agents started by other users');
    expect(helpText).toContain("harness provider's terms");
    expect(helpText).toContain('Choose Profile secret for personal credentials');
  });

  // Design §10 test 9: a secret_scope_restricted rejection shows the policy
  // toast, not "Capture failed", and does not open the conflict dialog.
  it('rejection: secret_scope_restricted shows the policy toast, not the conflict dialog', async () => {
    await makeCaptureEligible();
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        return Promise.resolve(json({ agentSecretsUserScopeOnly: false }));
      }
      if (path.includes('/exec')) {
        return Promise.resolve(
          json({
            output:
              'hub returned error 403: {"error":{"code":"secret_scope_restricted","message":"..."}}',
            exitCode: 1,
          })
        );
      }
      return Promise.resolve(json(noAuthAgent));
    });

    await openDialog();
    clickCapture();

    await vi.waitFor(() => expect(showToast).toHaveBeenCalled());
    expect(showToast.mock.calls[0][0]).toContain(
      'Your hub administrator only allows capturing credentials to your profile.'
    );
    expect(showToast.mock.calls[0][0]).not.toContain('Capture failed');

    const conflicts = (page as unknown as { captureAuthConflicts: string[] | null })
      .captureAuthConflicts;
    expect(conflicts).toBeNull();
  });

  // ptone/scion#8121: when container-script harnesses are disallowed, fallback
  // capture_auth.py is not staged (ptone/scion#622). Running python3 directly
  // on a missing script path exits 2 (colliding with _CA_EXIT_NO_CREDS = 2),
  // so /exec prechecks file existence and exits 127 when the script is absent.
  it('missing capture_auth.py (exit 127): prechecks script existence and shows unavailable toast instead of no-credentials or generic failure', async () => {
    await makeCaptureEligible();
    let execBody: { command: string[] } | null = null;
    fetcher.mockImplementation((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        return Promise.resolve(json({ agentSecretsUserScopeOnly: false }));
      }
      if (path.includes('/exec')) {
        execBody = JSON.parse(init!.body as string) as { command: string[] };
        return Promise.resolve(json({ output: '', exitCode: 127 }));
      }
      return Promise.resolve(json(noAuthAgent));
    });

    await openDialog();
    clickCapture();

    await vi.waitFor(() => expect(showToast).toHaveBeenCalled());
    expect(execBody).not.toBeNull();
    expect(execBody!.command.slice(0, 2)).toEqual(['python3', '-c']);
    expect(execBody!.command[2]).toContain('/home/scion/.scion/harness/capture_auth.py');
    expect(execBody!.command[2]).toContain('os.path.isfile');
    expect(execBody!.command[2]).toContain('127');
    expect(execBody!.command.slice(3)).toEqual(['--scope', 'project']);

    expect(showToast).toHaveBeenCalledWith(
      'Capture Auth is unavailable for this agent: no capture script is installed (container-script harnesses may be disabled on its broker).',
      'warning'
    );
    expect(showToast.mock.calls[0][0]).not.toContain('No credentials found yet');
    expect(showToast.mock.calls[0][0]).not.toContain('Capture failed');
    const conflicts = (page as unknown as { captureAuthConflicts: string[] | null })
      .captureAuthConflicts;
    expect(conflicts).toBeNull();
  });

  it('exit 0: shows success toast when credentials are captured', async () => {
    await makeCaptureEligible();
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        return Promise.resolve(json({ agentSecretsUserScopeOnly: false }));
      }
      if (path.includes('/exec')) {
        return Promise.resolve(json({ output: '', exitCode: 0 }));
      }
      return Promise.resolve(json(noAuthAgent));
    });

    await openDialog();
    clickCapture();
    await vi.waitFor(() =>
      expect(showToast).toHaveBeenCalledWith('Credentials captured successfully.', 'success')
    );
  });

  it('exit 2: shows no-credentials toast when capture_auth.py finds no credentials', async () => {
    await makeCaptureEligible();
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        return Promise.resolve(json({ agentSecretsUserScopeOnly: false }));
      }
      if (path.includes('/exec')) {
        return Promise.resolve(
          json({ output: 'capture-auth: no credentials found to capture', exitCode: 2 })
        );
      }
      return Promise.resolve(json(noAuthAgent));
    });

    await openDialog();
    clickCapture();
    await vi.waitFor(() =>
      expect(showToast).toHaveBeenCalledWith(
        'No credentials found yet. Authenticate first, then try again.',
        'neutral'
      )
    );
  });

  it('other non-zero exit codes: shows generic capture failed toast', async () => {
    await makeCaptureEligible();
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        return Promise.resolve(json({ agentSecretsUserScopeOnly: false }));
      }
      if (path.includes('/exec')) {
        return Promise.resolve(json({ output: 'unexpected error', exitCode: 1 }));
      }
      return Promise.resolve(json(noAuthAgent));
    });

    await openDialog();
    clickCapture();
    await vi.waitFor(() => expect(showToast).toHaveBeenCalledWith('Capture failed (exit 1).'));
  });

  // ptone/scion#5311 keeps §7's fresh read: the dialog bypasses the shared
  // per-page cache on every open, so a policy an admin turned off in another
  // tab re-enables Project on the next open, and the fresh result refreshes
  // the cache the other pages read.
  it('each open reads the policy fresh, past the shared settings cache', async () => {
    await makeCaptureEligible();
    let policy = true;
    let settingsFetches = 0;
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        settingsFetches += 1;
        return Promise.resolve(json({ agentSecretsUserScopeOnly: policy }));
      }
      return Promise.resolve(json(noAuthAgent));
    });
    // Another page already filled the cache with the policy on.
    await getPublicSettings();
    expect(settingsFetches).toBe(1);

    await openDialog();
    expect(settingsFetches).toBe(2);
    expect(radio('project')?.hasAttribute('disabled')).toBe(true);

    // An admin turns the policy off elsewhere.
    policy = false;
    (page as unknown as { captureAuthScopeDialogOpen: boolean }).captureAuthScopeDialogOpen = false;
    await page.updateComplete;
    await openDialog();

    expect(settingsFetches).toBe(3);
    expect(radio('project')?.hasAttribute('disabled')).toBe(false);
    // The fresh result is now what the other pages read, with no request.
    expect((await getPublicSettings())?.agentSecretsUserScopeOnly).toBe(false);
    expect(settingsFetches).toBe(3);
  });

  /** A promise plus its resolver, for controlling exactly when a mocked fetch settles. */
  function deferred<T>() {
    let resolve!: (value: T) => void;
    const promise = new Promise<T>((r) => {
      resolve = r;
    });
    return { promise, resolve };
  }

  // Round-1 review R1: sl-radio-group has no `disabled` property in
  // Shoelace 2.x, so the disable must live on each sl-radio. While the
  // settings fetch is in flight, both radios and Capture must be disabled;
  // once it resolves, they must return to the normal (unrestricted) state.
  it('while the settings fetch is in flight: both radios and Capture are disabled', async () => {
    await makeCaptureEligible();
    const pending = deferred<Response>();
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        return pending.promise;
      }
      return Promise.resolve(json(noAuthAgent));
    });

    captureAuthButton()!.click();
    await vi.waitFor(() => expect(scopeDialog()).not.toBeNull());
    await page.updateComplete;

    expect(
      (page as unknown as { captureAuthSettingsLoading: boolean }).captureAuthSettingsLoading
    ).toBe(true);
    expect(radio('project')?.hasAttribute('disabled')).toBe(true);
    expect(radio('user')?.hasAttribute('disabled')).toBe(true);
    expect(
      scopeDialog()?.querySelector('sl-button[variant="primary"]')?.hasAttribute('disabled')
    ).toBe(true);

    pending.resolve(json({ agentSecretsUserScopeOnly: false }));
    await vi.waitFor(() => {
      const state = page as unknown as { captureAuthSettingsLoading: boolean };
      expect(state.captureAuthSettingsLoading).toBe(false);
    });
    await page.updateComplete;

    expect(radio('project')?.hasAttribute('disabled')).toBe(false);
    expect(radio('user')?.hasAttribute('disabled')).toBe(false);
    expect(
      scopeDialog()?.querySelector('sl-button[variant="primary"]')?.hasAttribute('disabled')
    ).toBe(false);
  });

  // Round-1 review N2: an overlapping settings fetch from a fast
  // close/reopen must not let the older, slower response win, and must not
  // clear loading out from under the newer request.
  it('overlapping settings fetches: only the latest request applies', async () => {
    await makeCaptureEligible();
    const first = deferred<Response>();
    const second = deferred<Response>();
    let call = 0;
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        call += 1;
        return call === 1 ? first.promise : second.promise;
      }
      return Promise.resolve(json(noAuthAgent));
    });

    // First open starts the first (slow) fetch.
    captureAuthButton()!.click();
    await vi.waitFor(() => expect(scopeDialog()).not.toBeNull());

    // Close and reopen before the first fetch resolves — this starts the
    // second (fast) fetch while the first is still pending.
    (page as unknown as { captureAuthScopeDialogOpen: boolean }).captureAuthScopeDialogOpen = false;
    await page.updateComplete;
    captureAuthButton()!.click();
    await vi.waitFor(() => expect(scopeDialog()).not.toBeNull());

    // The second (newer) request resolves first, with the setting on.
    second.resolve(json({ agentSecretsUserScopeOnly: true }));
    await vi.waitFor(() => {
      const state = page as unknown as { captureAuthSettingsLoading: boolean };
      expect(state.captureAuthSettingsLoading).toBe(false);
    });
    await page.updateComplete;
    expect(
      (page as unknown as { agentSecretsUserScopeOnly: boolean }).agentSecretsUserScopeOnly
    ).toBe(true);
    expect((page as unknown as { captureAuthSelectedScope: string }).captureAuthSelectedScope).toBe(
      'user'
    );

    // The first (stale) request now resolves, with the setting off. It must
    // not overwrite the newer result or re-enable loading.
    first.resolve(json({ agentSecretsUserScopeOnly: false }));
    await Promise.resolve();
    await Promise.resolve();
    await page.updateComplete;

    expect(
      (page as unknown as { captureAuthSettingsLoading: boolean }).captureAuthSettingsLoading
    ).toBe(false);
    expect(
      (page as unknown as { agentSecretsUserScopeOnly: boolean }).agentSecretsUserScopeOnly
    ).toBe(true);
    expect(radio('project')?.hasAttribute('disabled')).toBe(true);
  });

  // Round-2 review nit 2: the other resolution order. The stale (older)
  // fetch settles first, while the newer one is still pending — it must
  // not apply its result, and loading must stay true (the dialog must not
  // look "ready" based on a stale response) until the newer fetch settles.
  it('overlapping settings fetches, stale-first order: the older result never applies and loading stays true until the newer one settles', async () => {
    await makeCaptureEligible();
    const first = deferred<Response>();
    const second = deferred<Response>();
    let call = 0;
    fetcher.mockImplementation((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.includes('/api/v1/settings/public')) {
        call += 1;
        return call === 1 ? first.promise : second.promise;
      }
      return Promise.resolve(json(noAuthAgent));
    });

    // First open starts the first (stale-to-be) fetch.
    captureAuthButton()!.click();
    await vi.waitFor(() => expect(scopeDialog()).not.toBeNull());

    // Close and reopen before it resolves — starts the second (newer) fetch.
    (page as unknown as { captureAuthScopeDialogOpen: boolean }).captureAuthScopeDialogOpen = false;
    await page.updateComplete;
    captureAuthButton()!.click();
    await vi.waitFor(() => expect(scopeDialog()).not.toBeNull());

    // The first (older, stale) request resolves first, with the setting
    // off. Applying this would be wrong on two counts: it is not the latest
    // request, and it would incorrectly clear loading while the newer
    // fetch is still in flight.
    first.resolve(json({ agentSecretsUserScopeOnly: false }));
    await Promise.resolve();
    await Promise.resolve();
    await page.updateComplete;

    expect(
      (page as unknown as { captureAuthSettingsLoading: boolean }).captureAuthSettingsLoading
    ).toBe(true);
    expect(
      (page as unknown as { agentSecretsUserScopeOnly: boolean }).agentSecretsUserScopeOnly
    ).toBe(false);
    expect((page as unknown as { captureAuthSelectedScope: string }).captureAuthSelectedScope).toBe(
      'project'
    );
    expect(radio('project')?.hasAttribute('disabled')).toBe(true); // still loading
    expect(radio('user')?.hasAttribute('disabled')).toBe(true); // still loading

    // The second (newer) request now resolves, with the setting on. This is
    // the one that must actually apply. Resolving it with a value that
    // differs from the stale one (and from the default) makes "applied" and
    // "not applied" observably distinguishable, unlike resolving both with
    // the already-default `false`.
    second.resolve(json({ agentSecretsUserScopeOnly: true }));
    await vi.waitFor(() => {
      const state = page as unknown as { captureAuthSettingsLoading: boolean };
      expect(state.captureAuthSettingsLoading).toBe(false);
    });
    await page.updateComplete;

    expect(
      (page as unknown as { agentSecretsUserScopeOnly: boolean }).agentSecretsUserScopeOnly
    ).toBe(true);
    expect((page as unknown as { captureAuthSelectedScope: string }).captureAuthSelectedScope).toBe(
      'user'
    );
    expect(radio('project')?.hasAttribute('disabled')).toBe(true); // restricted
    expect(radio('user')?.hasAttribute('disabled')).toBe(false);
  });

  // ptone/scion#2612: both dialogs render already open and fire no sl-show,
  // so the pane announces each one for the workspace's palette to close.
  describe('pane dialog open event', () => {
    /** Records each event that reaches the document, with whether `dialog` was rendered by then. */
    function recordDialogOpens(dialog: () => HTMLElement | null): {
      events: Event[];
      rendered: boolean[];
      stop: () => void;
    } {
      const events: Event[] = [];
      const rendered: boolean[] = [];
      const listener = (e: Event): void => {
        events.push(e);
        rendered.push(dialog() !== null);
      };
      document.addEventListener(TERMINAL_PANE_DIALOG_OPEN_EVENT, listener);
      return {
        events,
        rendered,
        stop: () => document.removeEventListener(TERMINAL_PANE_DIALOG_OPEN_EVENT, listener),
      };
    }

    function conflictDialog(): HTMLElement | null {
      return (
        page.shadowRoot?.querySelector<HTMLElement>('sl-dialog[label*="already exist"]') ?? null
      );
    }

    it('the scope dialog dispatches one bubbling, composed event per open, after it renders', async () => {
      await makeCaptureEligible();
      fetcher.mockImplementation((url) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.includes('/api/v1/settings/public')) {
          return Promise.resolve(json({ agentSecretsUserScopeOnly: false }));
        }
        return Promise.resolve(json(noAuthAgent));
      });
      const record = recordDialogOpens(scopeDialog);
      try {
        await openDialog();
        // Re-renders of the open dialog announce nothing new.
        (page as unknown as { captureAuthSelectedScope: string }).captureAuthSelectedScope = 'user';
        await page.updateComplete;
        expect(record.events).toHaveLength(1);
        expect(record.events[0].target).toBe(page);
        expect(record.events[0].bubbles).toBe(true);
        expect(record.events[0].composed).toBe(true);
        expect(record.rendered).toEqual([true]);

        (page as unknown as { captureAuthScopeDialogOpen: boolean }).captureAuthScopeDialogOpen =
          false;
        await page.updateComplete;
        expect(record.events).toHaveLength(1);
        await openDialog();
        expect(record.events).toHaveLength(2);
      } finally {
        record.stop();
      }
    });

    it('the secret-conflict dialog dispatches the event when the capture response opens it', async () => {
      await makeCaptureEligible();
      fetcher.mockImplementation((url) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.includes('/api/v1/settings/public')) {
          return Promise.resolve(json({ agentSecretsUserScopeOnly: false }));
        }
        if (path.includes('/exec')) {
          return Promise.resolve(json({ output: 'secret "API_KEY" already exists', exitCode: 1 }));
        }
        return Promise.resolve(json(noAuthAgent));
      });
      await openDialog();
      const record = recordDialogOpens(conflictDialog);
      try {
        clickCapture();
        await vi.waitFor(() => expect(conflictDialog()).not.toBeNull());
        await page.updateComplete;

        expect(record.events).toHaveLength(1);
        expect(record.rendered).toEqual([true]);
      } finally {
        record.stop();
      }
    });
  });
});

describe('focusTerminal()', () => {
  it('focuses the terminal once it exists', async () => {
    await mountToFrame();
    const xt = terminal.instances[0];
    xt.focus.mockClear();

    page.focusTerminal();

    expect(xt.focus).toHaveBeenCalledTimes(1);
  });

  it('focuses the pane itself before the terminal exists, so the terminal can take focus on connect', () => {
    document.body.append(page);
    expect(terminal.instances).toHaveLength(0);

    page.focusTerminal();

    expect(document.activeElement).toBe(page);
  });
});

describe('pane navigation', () => {
  it('"Open in graph" navigates through the shared helper (nav-click on document)', async () => {
    await mountToFrame();
    (page as unknown as { projectId: string }).projectId = 'proj 1';
    page.requestUpdate();
    await page.updateComplete;

    const paths: string[] = [];
    const onNav = (e: Event): void => {
      paths.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    document.addEventListener('nav-click', onNav);
    try {
      const button = page.shadowRoot!.querySelector<HTMLButtonElement>(
        'button[title="Open in graph"]'
      );
      expect(button).not.toBeNull();
      button!.click();
    } finally {
      document.removeEventListener('nav-click', onNav);
    }
    expect(paths).toEqual([`/agents/graph?project=proj%201&focus=${agentId}`]);
  });
});

describe('compact pane header (ptone/scion#4324)', () => {
  function toolbar(): HTMLElement {
    return page.shadowRoot!.querySelector<HTMLElement>('.toolbar')!;
  }

  function backLink(label: 'Back to Project' | 'Back to Agent'): HTMLAnchorElement | undefined {
    return [...toolbar().querySelectorAll<HTMLAnchorElement>('a.back-link')].find(
      (a) => (a.getAttribute('aria-label') ?? a.textContent!.replace('←', '').trim()) === label
    );
  }

  async function withProject(compact: boolean): Promise<void> {
    await mountConnected();
    (page as unknown as { projectId: string }).projectId = 'proj-1';
    page.compactHeader = compact;
    page.requestUpdate();
    await page.updateComplete;
  }

  /** The path main.ts's document-level link interception would navigate to. */
  function clickedHref(anchor: HTMLAnchorElement): string | null {
    let href: string | null = null;
    const onClick = (e: MouseEvent): void => {
      const a = e.composedPath().find((el) => el instanceof HTMLAnchorElement) as
        | HTMLAnchorElement
        | undefined;
      href = a?.getAttribute('href') ?? null;
      e.preventDefault();
    };
    document.addEventListener('click', onClick);
    try {
      anchor.click();
    } finally {
      document.removeEventListener('click', onClick);
    }
    return href;
  }

  it('shows folder and cpu icons, labelled, with tooltips and the same destinations', async () => {
    await withProject(true);

    expect(toolbar().querySelector('scion-breadcrumb')).toBeNull();

    const project = backLink('Back to Project')!;
    expect(project.classList.contains('compact')).toBe(true);
    expect(project.getAttribute('href')).toBe('/projects/proj-1');
    expect(project.querySelector('sl-icon')!.getAttribute('name')).toBe('folder');
    expect(project.textContent!.trim()).toBe('');
    expect(project.closest('sl-tooltip')!.getAttribute('content')).toBe('Back to Project');
    expect(clickedHref(project)).toBe('/projects/proj-1');

    const agent = backLink('Back to Agent')!;
    expect(agent.classList.contains('compact')).toBe(true);
    expect(agent.getAttribute('href')).toBe(`/agents/${agentId}`);
    expect(agent.querySelector('sl-icon')!.getAttribute('name')).toBe('cpu');
    expect(agent.querySelector('[aria-hidden="true"]')).not.toBeNull();
    expect(agent.textContent!.trim()).toBe('');
    expect(agent.closest('sl-tooltip')!.getAttribute('content')).toBe('Back to Agent');
    expect(clickedHref(agent)).toBe(`/agents/${agentId}`);

    expect(toolbar().textContent).not.toContain('Back to Project');
    expect(toolbar().textContent).not.toContain('Back to Agent');
  });

  it('renders a two-link breadcrumb with no current crumb in full mode (#9025)', async () => {
    await withProject(false);

    expect(toolbar().querySelector('a.back-link')).toBeNull();
    const crumbEl = toolbar().querySelector<ScionBreadcrumb>('scion-breadcrumb.toolbar-crumbs')!;
    expect(crumbEl).not.toBeNull();
    await crumbEl.updateComplete;

    expect(crumbTuples(toolbar())).toEqual([
      ['proj-1', '/projects/proj-1'],
      ['test', `/agents/${agentId}`],
    ]);
    expect(crumbEl.crumbs.every((c) => c.truncate)).toBe(true);
    expect(crumbEl.shadowRoot!.querySelector('[aria-current]')).toBeNull();

    const anchors = [...crumbEl.shadowRoot!.querySelectorAll<HTMLAnchorElement>('a')];
    expect(anchors).toHaveLength(2);
    expect(clickedHref(anchors[0])).toBe('/projects/proj-1');
    expect(clickedHref(anchors[1])).toBe(`/agents/${agentId}`);
  });

  it('omits the project crumb in full mode when the agent has no project', async () => {
    await mountConnected();
    page.compactHeader = false;
    page.requestUpdate();
    await page.updateComplete;

    expect(crumbTuples(toolbar())).toEqual([['test', `/agents/${agentId}`]]);
  });

  it('omits navigation links when mounted before open() binds an agentId', async () => {
    const unbound = document.createElement('scion-terminal-pane');
    document.body.append(unbound);
    try {
      await unbound.updateComplete;
      const bar = unbound.shadowRoot!.querySelector<HTMLElement>('.toolbar')!;
      expect(bar.querySelector('scion-breadcrumb')).toBeNull();
      expect(bar.querySelector('a.back-link')).toBeNull();

      unbound.compactHeader = true;
      unbound.requestUpdate();
      await unbound.updateComplete;
      expect(bar.querySelector('scion-breadcrumb')).toBeNull();
      expect(bar.querySelector('a.back-link')).toBeNull();
    } finally {
      unbound.dispose();
      unbound.remove();
    }
  });

  it('URL-encodes projectId in full-mode breadcrumb and compact icon links (#9025)', async () => {
    await mountConnected();
    (page as unknown as { projectId: string }).projectId = 'proj/a b?x';
    page.compactHeader = false;
    page.requestUpdate();
    await page.updateComplete;

    expect(crumbTuples(toolbar())).toEqual([
      ['proj/a b?x', '/projects/proj%2Fa%20b%3Fx'],
      ['test', `/agents/${agentId}`],
    ]);

    page.compactHeader = true;
    page.requestUpdate();
    await page.updateComplete;

    const project = backLink('Back to Project')!;
    expect(project.getAttribute('href')).toBe('/projects/proj%2Fa%20b%3Fx');
  });

  it('shows project display name or slug in full breadcrumb and compact tooltip (#8731, #9025)', async () => {
    await withProject(false);
    (page as unknown as { agent: { project?: string; projectSlug?: string } }).agent = {
      project: 'Billing Service',
      projectSlug: 'billing-service',
    };
    page.requestUpdate();
    await page.updateComplete;

    expect(crumbTuples(toolbar())).toEqual([
      ['Billing Service', '/projects/proj-1'],
      ['test', `/agents/${agentId}`],
    ]);

    // Falls back to slug when display name is blank.
    (page as unknown as { agent: { project?: string; projectSlug?: string } }).agent = {
      project: '   ',
      projectSlug: 'billing-service',
    };
    page.requestUpdate();
    await page.updateComplete;
    expect(crumbTuples(toolbar())).toEqual([
      ['billing-service', '/projects/proj-1'],
      ['test', `/agents/${agentId}`],
    ]);

    // Compact mode uses project name in tooltip and aria-label.
    page.compactHeader = true;
    page.requestUpdate();
    await page.updateComplete;
    const compactLink = toolbar().querySelector<HTMLAnchorElement>('a.back-link.compact')!;
    expect(compactLink.getAttribute('aria-label')).toBe('Back to billing-service');
    expect(compactLink.closest('sl-tooltip')!.getAttribute('content')).toBe(
      'Back to billing-service'
    );
  });

  it('overrides breadcrumb host margins and sizing for toolbar layout', () => {
    const styles = (
      customElements.get('scion-terminal-pane') as unknown as {
        styles: { cssText: string };
      }
    ).styles.cssText.replace(/\s+/g, ' ');
    expect(styles).toMatch(
      /scion-breadcrumb\.toolbar-crumbs \{[^}]*width: auto;[^}]*margin-bottom: 0;[^}]*flex-shrink: 1;[^}]*min-width: 0;[^}]*container-type: normal;/
    );
  });

  it('keeps the agent name readable and the header buttons full size', async () => {
    await withProject(true);
    const styles = (
      customElements.get('scion-terminal-pane') as unknown as {
        styles: { cssText: string };
      }
    ).styles.cssText.replace(/\s+/g, ' ');
    // The name shrinks first, with an ellipsis, to a minimum width: 4rem,
    // or the name's own length when it is shorter.
    expect(styles).toMatch(
      /\.agent-name \{[^}]*flex: 0 1 auto;[^}]*min-width: min\(4rem, calc\(var\(--agent-name-chars, 8\) \* 1ch\)\);[^}]*text-overflow: ellipsis;/
    );
    // The back links, separator, window toggle and action buttons do not shrink.
    expect(styles).toMatch(
      /\.back-link, \.separator, \.toggle-group, \.pane-action-btn \{ flex-shrink: 0; \}/
    );
    // And those are the elements the compact header renders.
    const bar = toolbar();
    // The agent is named 'test': its 4 characters cap the minimum width.
    const name = bar.querySelector<HTMLElement>('.agent-name')!;
    expect(name.textContent).toBe('test');
    expect(name.style.getPropertyValue('--agent-name-chars')).toBe('4');
    expect(bar.querySelector('.toggle-group')).not.toBeNull();
    expect(bar.querySelectorAll('a.back-link.compact')).toHaveLength(2);
    expect(bar.querySelector('.pane-action-btn')).not.toBeNull();
  });

  it('applies compact class and tightened spacing rules to the toolbar in compact mode (ptone/scion#4430)', async () => {
    await withProject(false);
    expect(toolbar().classList.contains('compact')).toBe(false);

    page.compactHeader = true;
    await page.updateComplete;
    expect(toolbar().classList.contains('compact')).toBe(true);
    expect(toolbar().classList.contains('phone')).toBe(false);

    // Loading state also preserves the compact class on .toolbar.
    (page as unknown as { loading: boolean }).loading = true;
    await page.updateComplete;
    expect(toolbar().classList.contains('compact')).toBe(true);
    (page as unknown as { loading: boolean }).loading = false;
    await page.updateComplete;

    // Phone chrome keeps its own class alongside compact, and compact CSS is
    // scoped to :not(.phone) so phone touch targets stay unchanged.
    page.phoneChrome = true;
    await page.updateComplete;
    expect(toolbar().classList.contains('phone')).toBe(true);
    expect(toolbar().classList.contains('compact')).toBe(true);
    page.phoneChrome = false;
    await page.updateComplete;

    const styles = (
      customElements.get('scion-terminal-pane') as unknown as {
        styles: { cssText: string };
      }
    ).styles.cssText.replace(/\s+/g, ' ');
    expect(styles).toMatch(
      /\.toolbar\.compact:not\(\.phone\) \{[^}]*gap: 0\.375rem;[^}]*padding-inline: 0\.5rem;/
    );
    expect(styles).toMatch(
      /\.toolbar\.compact:not\(\.phone\) \.toolbar-tail \{[^}]*gap: 0\.375rem;/
    );
    expect(styles).toMatch(
      /\.toolbar\.compact:not\(\.phone\) \.back-link\.compact, \.toolbar\.compact:not\(\.phone\) \.pane-action-btn \{[^}]*width: 28px;[^}]*height: 28px;/
    );
    expect(styles).toMatch(
      /\.toolbar\.compact:not\(\.phone\) \.toggle-group button \{[^}]*width: 32px;[^}]*height: 28px;/
    );
  });

  it('defines narrow-container toolbar rules and renders overflow menu items (ptone/scion#9406)', async () => {
    await withProject(true);
    const styles = (
      customElements.get('scion-terminal-pane') as unknown as {
        styles: { cssText: string };
      }
    ).styles.cssText.replace(/\s+/g, ' ');
    expect(styles).toContain('container-type: inline-size;');
    expect(styles).toContain('container-name: terminal-toolbar;');
    expect(styles).toContain('@container terminal-toolbar (max-width: 520px)');
    expect(styles).toContain('@container terminal-toolbar (max-width: 360px)');

    // Populate secondary actions so all overflow entries render.
    const internal = page as unknown as {
      userId: string;
      exposedPorts: Array<{ port: number; label?: string }>;
      agent: Record<string, unknown>;
      agentPhase: string;
      connected: boolean;
      idle: boolean;
    };
    internal.userId = 'user-1';
    internal.exposedPorts = [{ port: 3000, label: 'Preview' }];
    internal.agent = {
      id: agentId,
      name: 'test',
      phase: 'running',
      harnessAuth: 'none',
      resolvedHarness: 'claude',
      _capabilities: { actions: ['read', 'attach', 'port_access'] },
    };
    internal.agentPhase = 'running';
    page.requestUpdate();
    await page.updateComplete;

    const bar = toolbar();
    const overflow = bar.querySelector('sl-dropdown.toolbar-overflow')!;
    expect(overflow).not.toBeNull();
    expect(overflow.hasAttribute('hoist')).toBe(true);
    const trigger = overflow.querySelector<HTMLButtonElement>('button.toolbar-overflow-btn')!;
    expect(trigger.getAttribute('aria-label')).toBe('More actions');

    const label = overflow.querySelector('sl-menu-label.toolbar-overflow-agent-label')!;
    expect(label.textContent?.trim()).toContain('test');

    const values = [...overflow.querySelectorAll('sl-menu-item')].map((el) =>
      el.getAttribute('value')
    );
    expect(values).toContain('graph');
    expect(values).toContain('port:3000');
    expect(values).toContain('capture-auth');

    // Status indicator keeps accessible label when text is hidden in narrow containers.
    const indicator = bar.querySelector<HTMLElement>('.status-indicator')!;
    expect(indicator.getAttribute('aria-label')).toBe('Connected');
    expect(indicator.querySelector('.status-label')?.textContent).toBe('Connected');

    // Opening a port from the overflow menu uses window.open with the proxy URL.
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null);
    try {
      const menu = overflow.querySelector('sl-menu')!;
      menu.dispatchEvent(
        new CustomEvent('sl-select', { detail: { item: { value: 'port:3000' } } })
      );
      expect(openSpy).toHaveBeenCalledWith(
        `/api/v1/agents/${agentId}/ports/3000/proxy/`,
        '_blank',
        'noopener'
      );
    } finally {
      openSpy.mockRestore();
    }
  });
});

describe('clipboard guard (ptone/scion#7555)', () => {
  const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');

  function setClipboard(value: unknown): void {
    Object.defineProperty(navigator, 'clipboard', { value, configurable: true });
  }

  afterEach(() => {
    if (originalClipboard) Object.defineProperty(navigator, 'clipboard', originalClipboard);
    else delete (navigator as unknown as Record<string, unknown>).clipboard;
    showToast.mockClear();
  });

  /** Mounts a focused, connected pane whose terminal has `selection` selected. */
  async function mountWithSelection(selection: string): Promise<{
    keyHandler: (e: KeyboardEvent) => boolean;
    osc52: (data: string) => boolean;
  }> {
    await mountConnected();
    const xt = terminal.instances[0] as unknown as {
      attachCustomKeyEventHandler: ReturnType<typeof vi.fn>;
      parser: { registerOscHandler: ReturnType<typeof vi.fn> };
      hasSelection: () => boolean;
      getSelection: () => string;
    };
    xt.hasSelection = (): boolean => selection.length > 0;
    xt.getSelection = (): string => selection;
    (page as unknown as { _focused: boolean })._focused = true;
    showToast.mockClear();
    const keyHandler = xt.attachCustomKeyEventHandler.mock.calls[0][0] as (
      e: KeyboardEvent
    ) => boolean;
    const osc52 = xt.parser.registerOscHandler.mock.calls.find(
      (c: unknown[]) => c[0] === 52
    )![1] as (data: string) => boolean;
    return { keyHandler, osc52 };
  }

  const key = (k: string, init: KeyboardEventInit = {}): KeyboardEvent =>
    new KeyboardEvent('keydown', { key: k, ctrlKey: true, ...init });

  it.each([
    ['Ctrl+C', key('c')],
    ['Ctrl+Shift+C', key('C', { shiftKey: true })],
  ])('%s copies the selection and shows "Copied"', async (_name, event) => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    setClipboard({ writeText });
    const { keyHandler } = await mountWithSelection('selected text');
    expect(keyHandler(event)).toBe(false);
    await vi.waitFor(() => expect(showToast).toHaveBeenCalledWith('Copied', 'success'));
    expect(writeText).toHaveBeenCalledWith('selected text');
  });

  it.each([
    ['Ctrl+C', key('c')],
    ['Ctrl+Shift+C', key('C', { shiftKey: true })],
  ])(
    '%s shows "Could not copy", without throwing, when the clipboard is unavailable',
    async (_name, event) => {
      setClipboard(undefined);
      const { keyHandler } = await mountWithSelection('selected text');
      expect(() => keyHandler(event)).not.toThrow();
      await vi.waitFor(() => expect(showToast).toHaveBeenCalledWith('Could not copy', 'danger'));
      expect(showToast).toHaveBeenCalledTimes(1);
    }
  );

  it.each([
    ['Ctrl+V', key('v')],
    ['Ctrl+Shift+V', key('V', { shiftKey: true })],
  ])('%s does not throw or toast when the clipboard is unavailable', async (_name, event) => {
    setClipboard(undefined);
    const { keyHandler } = await mountWithSelection('');
    const socket = FakeSocket.instances[0];
    socket.send.mockClear();
    expect(() => keyHandler(event)).not.toThrow();
    await Promise.resolve();
    await Promise.resolve();
    expect(showToast).not.toHaveBeenCalled();
    expect(socket.send).not.toHaveBeenCalled();
  });

  it('OSC 52 program writes and reads do not throw or toast when the clipboard is unavailable', async () => {
    setClipboard(undefined);
    const { osc52 } = await mountWithSelection('');
    expect(() => osc52(`c;${btoa('from the program')}`)).not.toThrow();
    expect(() => osc52('c;?')).not.toThrow();
    await Promise.resolve();
    await Promise.resolve();
    expect(showToast).not.toHaveBeenCalled();
  });

  it('OSC 52 program writes go to the clipboard without a toast', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    setClipboard({ writeText });
    const { osc52 } = await mountWithSelection('');
    osc52(`c;${btoa('from the program')}`);
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith('from the program'));
    expect(showToast).not.toHaveBeenCalled();
  });
});

describe('suspended agent resume in terminal pane (#8954)', () => {
  function setupSuspendedAgent(overrides: Record<string, unknown> = {}) {
    page.dispose();
    page.remove();
    FakeSocket.instances = [];
    FakeEventSource.instances = [];
    terminal.instances.length = 0;

    const suspendedAgent = {
      id: agentId,
      name: 'test-agent',
      phase: 'suspended',
      suspendReason: 'user',
      _capabilities: { actions: ['lifecycle', 'attach'] },
      ...overrides,
    };

    fetcher.mockImplementation((url, init) => {
      const href = requestUrl(url);
      if (href.endsWith(`/api/v1/agents/${agentId}/start`) && init?.method === 'POST') {
        return Promise.resolve(json({ ...suspendedAgent, phase: 'starting' }));
      }
      if (href.endsWith(`/api/v1/agents/${agentId}`)) {
        return Promise.resolve(json(suspendedAgent));
      }
      return Promise.resolve(json({ ok: true }));
    });

    registry = new TerminalSessionRegistry(
      { hubUrl: window.location.origin, accountId: 'account-1' },
      zeroJitter
    );
    page = document.createElement('scion-terminal-pane');
    page.open(registry, agentId);
    document.body.append(page);
    return suspendedAgent;
  }

  it('shows Resume button when agent is suspended and user has lifecycle capability', async () => {
    setupSuspendedAgent();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });
    expect(
      page.shadowRoot?.querySelector('[data-testid="terminal-resume-unauthorized"]')
    ).toBeNull();
    expect(page.shadowRoot?.querySelector('.error-state')?.textContent).toContain(
      'Agent suspended'
    );
  });

  it('hides Resume button and explains who can resume when user lacks lifecycle capability', async () => {
    setupSuspendedAgent({ _capabilities: { actions: ['attach'] } });
    await vi.waitFor(() => {
      expect(
        page.shadowRoot?.querySelector('[data-testid="terminal-resume-unauthorized"]')
      ).not.toBeNull();
    });
    expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).toBeNull();
    const text = page.shadowRoot!.querySelector('.error-state')!.textContent!;
    expect(text).toContain('Agent suspended');
    expect(text).toMatch(/owner|admin/i);
  });

  it('resumes a suspended agent and auto-connects once when SSE reports running', async () => {
    setupSuspendedAgent({ suspendReason: 'idle' });
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });

    // Open SSE so status updates flow to metadata.
    const source = FakeEventSource.instances[0];
    source.onopen?.();
    await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));

    let isRunning = false;
    fetcher.mockImplementation((url, init) => {
      const href = requestUrl(url);
      if (href.endsWith(`/api/v1/agents/${agentId}/start`) && init?.method === 'POST') {
        return Promise.resolve(json({ id: agentId, name: 'test-agent', phase: 'starting' }));
      }
      if (href.endsWith(`/api/v1/agents/${agentId}`)) {
        return Promise.resolve(
          json({
            id: agentId,
            name: 'test-agent',
            phase: isRunning ? 'running' : 'starting',
            _capabilities: { actions: ['lifecycle', 'attach'] },
          })
        );
      }
      return Promise.resolve(json({ ok: true }));
    });

    const resumeBtn = page.shadowRoot!.querySelector<HTMLElement>(
      '[data-testid="terminal-resume-btn"]'
    )!;
    resumeBtn.click();

    await vi.waitFor(() => {
      expect(fetcher).toHaveBeenCalledWith(
        `/api/v1/agents/${agentId}/start`,
        expect.objectContaining({ method: 'POST' })
      );
    });
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('.error-state')?.textContent).toMatch(/starting/i);
    });

    // SSE reports agent is running -> auto-connects once.
    isRunning = true;
    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.status`,
          data: { phase: 'running', activity: 'idle' },
        }),
      })
    );

    await vi.waitFor(() => {
      frames.splice(0).forEach((frame) => frame(0));
      expect(FakeSocket.instances).toHaveLength(1);
    });
    FakeSocket.instances[0].open();
    FakeSocket.instances[0].data();
    await page.updateComplete;
    expect(page.session?.state.connection).toBe('connected');
    expect(FakeSocket.instances).toHaveLength(1);
  });

  it('shows error and re-enables Resume when POST /start fails', async () => {
    showToast.mockClear();
    setupSuspendedAgent();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });

    fetcher.mockImplementation((url, init) => {
      const href = requestUrl(url);
      if (href.endsWith(`/api/v1/agents/${agentId}/start`) && init?.method === 'POST') {
        return Promise.resolve(json({ error: { message: 'Broker unavailable' } }, 503));
      }
      return Promise.resolve(
        json({
          id: agentId,
          name: 'test-agent',
          phase: 'suspended',
          suspendReason: 'user',
          _capabilities: { actions: ['lifecycle', 'attach'] },
        })
      );
    });

    // Pre-mounted empty alert live region exists before triggering Resume.
    const preErrorRegion = page.shadowRoot?.querySelector<HTMLElement>(
      '.error-state .resume-error[role="alert"][data-testid="terminal-resume-error"]'
    );
    expect(preErrorRegion).not.toBeNull();
    expect(preErrorRegion?.textContent?.trim()).toBe('');
    expect(preErrorRegion?.classList.contains('idle')).toBe(true);

    page.shadowRoot!.querySelector<HTMLElement>('[data-testid="terminal-resume-btn"]')!.click();

    await vi.waitFor(() => {
      const errEl = page.shadowRoot?.querySelector('[data-testid="terminal-resume-error"]');
      expect(errEl).toBe(preErrorRegion);
      expect(errEl?.classList.contains('idle')).toBe(false);
      expect(errEl?.textContent).toContain('Broker unavailable');
      expect(errEl?.getAttribute('role')).toBe('alert');
    });
    // Inline role="alert" announces the failure without a duplicate toast alert.
    expect(showToast).not.toHaveBeenCalled();
    expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('clears starting state without looping if agent stops again after resume', async () => {
    setupSuspendedAgent();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });
    const source = FakeEventSource.instances[0];
    source.onopen?.();
    await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));

    const preStatusRegion = page.shadowRoot?.querySelector<HTMLElement>(
      '.error-state .resume-progress[role="status"]'
    );
    const preErrorRegion = page.shadowRoot?.querySelector<HTMLElement>(
      '.error-state .resume-error[role="alert"][data-testid="terminal-resume-error"]'
    );
    expect(preStatusRegion).not.toBeNull();
    expect(preStatusRegion?.getAttribute('aria-live')).toBe('polite');
    expect(preStatusRegion?.getAttribute('aria-atomic')).toBe('true');
    expect(preStatusRegion?.textContent?.trim()).toBe('');
    expect(preStatusRegion?.classList.contains('idle')).toBe(true);
    expect(preErrorRegion).not.toBeNull();
    expect(preErrorRegion?.textContent?.trim()).toBe('');
    expect(preErrorRegion?.classList.contains('idle')).toBe(true);

    page.shadowRoot!.querySelector<HTMLElement>('[data-testid="terminal-resume-btn"]')!.click();
    await vi.waitFor(() => {
      const statusEl = page.shadowRoot?.querySelector('.error-state [role="status"]');
      expect(statusEl).toBe(preStatusRegion);
      expect(statusEl?.classList.contains('idle')).toBe(false);
      expect(statusEl?.getAttribute('aria-live')).toBe('polite');
      expect(statusEl?.textContent).toMatch(/starting/i);
    });

    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.status`,
          data: { phase: 'error' },
        }),
      })
    );
    await vi.waitFor(() => {
      const errEl = page.shadowRoot?.querySelector('[data-testid="terminal-resume-error"]');
      expect(errEl).toBe(preErrorRegion);
      expect(errEl?.classList.contains('idle')).toBe(false);
      expect(errEl?.textContent?.trim()).not.toBe('');
      expect(errEl?.getAttribute('role')).toBe('alert');
    });
    expect(preStatusRegion?.textContent?.trim()).toBe('');
    expect(preStatusRegion?.classList.contains('idle')).toBe(true);
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('shows Resume button in disconnected overlay when a connected agent is suspended', async () => {
    await mountConnected();
    const source = FakeEventSource.instances[0];
    source.onopen?.();
    fetcher.mockResolvedValue(
      json({
        id: agentId,
        name: 'test',
        phase: 'suspended',
        suspendReason: 'idle',
        _capabilities: { actions: ['lifecycle', 'attach'] },
      })
    );
    await registry.metadata.refresh(agentId);
    page.session?.markUnavailable(
      'agent-stopped',
      'Agent phase is suspended. Terminal is not available until the agent has started.'
    );
    await page.updateComplete;

    expect(
      page.shadowRoot?.querySelector('.disconnected-overlay [data-testid="terminal-resume-btn"]')
    ).not.toBeNull();
  });

  it('does not create duplicate sockets or loop when agent flaps suspended -> running -> suspended', async () => {
    setupSuspendedAgent({ suspendReason: 'idle' });
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });
    const source = FakeEventSource.instances[0];
    source.onopen?.();
    await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));

    let currentPhase = 'starting';
    fetcher.mockImplementation((url, init) => {
      const href = requestUrl(url);
      if (href.endsWith(`/api/v1/agents/${agentId}/start`) && init?.method === 'POST') {
        return Promise.resolve(json({ id: agentId, name: 'test-agent', phase: 'starting' }));
      }
      if (href.endsWith(`/api/v1/agents/${agentId}`)) {
        return Promise.resolve(
          json({
            id: agentId,
            name: 'test-agent',
            phase: currentPhase,
            _capabilities: { actions: ['lifecycle', 'attach'] },
          })
        );
      }
      return Promise.resolve(json({ ok: true }));
    });

    page.shadowRoot!.querySelector<HTMLElement>('[data-testid="terminal-resume-btn"]')!.click();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('.error-state')?.textContent).toMatch(/starting/i);
    });

    // Flaps: running -> suspended before socket connects, then running again.
    currentPhase = 'suspended';
    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.status`,
          data: { phase: 'running', activity: 'idle' },
        }),
      })
    );
    await vi.waitFor(() => expect(page.session?.state.connection).toBe('unavailable'));
    expect(FakeSocket.instances).toHaveLength(0);

    // A second running event after the flap must not loop or open a socket without a fresh Resume.
    currentPhase = 'running';
    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.status`,
          data: { phase: 'running', activity: 'idle' },
        }),
      })
    );
    await Promise.resolve();
    await Promise.resolve();
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('navigating away (setVisible(false)) clears pending resume wait and does not dial in background', async () => {
    setupSuspendedAgent();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });
    const source = FakeEventSource.instances[0];
    source.onopen?.();
    await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));

    page.shadowRoot!.querySelector<HTMLElement>('[data-testid="terminal-resume-btn"]')!.click();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('.error-state')?.textContent).toMatch(/starting/i);
    });

    page.setVisible(false);
    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.status`,
          data: { phase: 'running', activity: 'idle' },
        }),
      })
    );
    await Promise.resolve();
    await Promise.resolve();
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('deduplicates rapid double-click on Resume so only one POST /start is sent', async () => {
    setupSuspendedAgent();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });

    let resolveStart!: (res: Response) => void;
    const pendingStart = new Promise<Response>((resolve) => {
      resolveStart = resolve;
    });
    let startPosts = 0;
    fetcher.mockImplementation((url, init) => {
      const href = requestUrl(url);
      if (href.endsWith(`/api/v1/agents/${agentId}/start`) && init?.method === 'POST') {
        startPosts += 1;
        return pendingStart;
      }
      return Promise.resolve(
        json({
          id: agentId,
          name: 'test-agent',
          phase: 'starting',
          _capabilities: { actions: ['lifecycle', 'attach'] },
        })
      );
    });

    // Pre-mounted empty status live region exists before triggering Resume.
    const preStatusRegion = page.shadowRoot?.querySelector<HTMLElement>(
      '.error-state .resume-progress[role="status"]'
    );
    expect(preStatusRegion).not.toBeNull();
    expect(preStatusRegion?.getAttribute('aria-live')).toBe('polite');
    expect(preStatusRegion?.getAttribute('aria-atomic')).toBe('true');
    expect(preStatusRegion?.textContent?.trim()).toBe('');
    expect(preStatusRegion?.classList.contains('idle')).toBe(true);

    const btn = page.shadowRoot!.querySelector<HTMLElement>('[data-testid="terminal-resume-btn"]')!;
    btn.click();
    btn.click();

    expect(startPosts).toBe(1);
    await page.updateComplete;
    const statusEl = page.shadowRoot?.querySelector('.error-state [role="status"]');
    expect(statusEl).toBe(preStatusRegion);
    expect(statusEl?.classList.contains('idle')).toBe(false);
    expect(statusEl?.getAttribute('aria-live')).toBe('polite');
    expect(statusEl?.textContent).toMatch(/resuming/i);

    resolveStart(json({ id: agentId, name: 'test-agent', phase: 'starting' }));
    await vi.waitFor(() => {
      const startingEl = page.shadowRoot?.querySelector('.error-state [role="status"]');
      expect(startingEl).toBe(preStatusRegion);
      expect(startingEl?.textContent).toMatch(/starting/i);
    });
    expect(startPosts).toBe(1);
  });

  it('handles 403 resume failure with inline role="alert" error and capability refresh', async () => {
    showToast.mockClear();
    setupSuspendedAgent();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });
    const source = FakeEventSource.instances[0];
    source.onopen?.();
    await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));

    let metadataRefreshes = 0;
    fetcher.mockImplementation((url, init) => {
      const href = requestUrl(url);
      if (href.endsWith(`/api/v1/agents/${agentId}/start`) && init?.method === 'POST') {
        return Promise.resolve(
          json({ error: { message: 'Forbidden: lifecycle permission required' } }, 403)
        );
      }
      if (href.endsWith(`/api/v1/agents/${agentId}`)) {
        metadataRefreshes += 1;
        return Promise.resolve(
          json({
            id: agentId,
            name: 'test-agent',
            phase: 'suspended',
            suspendReason: 'user',
            _capabilities: { actions: ['attach'] },
          })
        );
      }
      return Promise.resolve(json({ ok: true }));
    });

    const preErrorRegion = page.shadowRoot?.querySelector<HTMLElement>(
      '.error-state .resume-error[role="alert"][data-testid="terminal-resume-error"]'
    );
    expect(preErrorRegion).not.toBeNull();
    expect(preErrorRegion?.textContent?.trim()).toBe('');
    expect(preErrorRegion?.classList.contains('idle')).toBe(true);

    page.shadowRoot!.querySelector<HTMLElement>('[data-testid="terminal-resume-btn"]')!.click();

    await vi.waitFor(() => {
      const errEl = page.shadowRoot?.querySelector('[data-testid="terminal-resume-error"]');
      expect(errEl).toBe(preErrorRegion);
      expect(errEl?.classList.contains('idle')).toBe(false);
      expect(errEl?.textContent).toContain('Forbidden: lifecycle permission required');
      expect(errEl?.getAttribute('role')).toBe('alert');
    });
    await vi.waitFor(() => {
      expect(metadataRefreshes).toBeGreaterThanOrEqual(1);
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).toBeNull();
      expect(
        page.shadowRoot?.querySelector('[data-testid="terminal-resume-unauthorized"]')
      ).not.toBeNull();
    });
    expect(showToast).not.toHaveBeenCalled();
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('clears resume wait on delete-mid-resume without stale suspend hint or reconnect', async () => {
    setupSuspendedAgent({ suspendReason: 'user' });
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });
    expect(page.shadowRoot?.querySelector('.suspend-hint')?.textContent).toContain(
      'Suspended by a user'
    );

    const source = FakeEventSource.instances[0];
    source.onopen?.();
    await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));

    page.shadowRoot!.querySelector<HTMLElement>('[data-testid="terminal-resume-btn"]')!.click();
    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('.error-state')?.textContent).toMatch(/starting/i);
    });

    // Agent is deleted while resume is waiting for startup.
    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.deleted`,
          data: {},
        }),
      })
    );
    await page.updateComplete;

    // Metadata availability === 'deleted' clears the suspend hint on its own
    // before markUnavailable('agent-deleted', ...) runs.
    expect(page.shadowRoot?.querySelector('.suspend-hint')).toBeNull();
    expect(page.shadowRoot?.querySelector('.error-state')?.textContent).not.toContain(
      'Suspended by a user'
    );

    page.session?.markUnavailable('agent-deleted', 'Agent was deleted.');
    await page.updateComplete;

    expect(page.shadowRoot?.querySelector('.error-state')?.textContent).not.toMatch(/starting/i);
    expect(page.shadowRoot?.querySelector('.suspend-hint')).toBeNull();
    expect(page.shadowRoot?.querySelector('.error-state')?.textContent).not.toContain(
      'Suspended by a user'
    );
    expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).toBeNull();

    // Even if a stale running status arrives afterward, no reconnect is attempted.
    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.status`,
          data: { phase: 'running', activity: 'idle' },
        }),
      })
    );
    await Promise.resolve();
    await Promise.resolve();
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('gates suspendReasonHint on isSuspended and uses live regions in disconnected overlay', async () => {
    showToast.mockClear();
    await mountConnected();
    const source = FakeEventSource.instances[0];
    source.onopen?.();
    let resolveStart!: (res: Response) => void;
    const pendingStart = new Promise<Response>((resolve) => {
      resolveStart = resolve;
    });
    fetcher.mockImplementation((url, init) => {
      const href = requestUrl(url);
      if (href.endsWith(`/api/v1/agents/${agentId}/start`) && init?.method === 'POST') {
        return pendingStart;
      }
      return Promise.resolve(
        json({
          id: agentId,
          name: 'test',
          phase: 'suspended',
          suspendReason: 'user',
          _capabilities: { actions: ['lifecycle', 'attach'] },
        })
      );
    });
    await registry.metadata.refresh(agentId);
    page.session?.markUnavailable(
      'agent-stopped',
      'Agent phase is suspended. Terminal is not available until the agent has started.'
    );
    await page.updateComplete;

    expect(page.shadowRoot?.querySelector('.disconnected-overlay')?.textContent).toContain(
      'Suspended by a user'
    );

    // Pre-mounted empty live regions exist in the disconnected overlay before triggering Resume.
    const preStatusRegion = page.shadowRoot?.querySelector<HTMLElement>(
      '.disconnected-overlay .overlay-resume-status[role="status"]'
    );
    const preErrorRegion = page.shadowRoot?.querySelector<HTMLElement>(
      '.disconnected-overlay .overlay-resume-error[role="alert"][data-testid="terminal-resume-error"]'
    );
    expect(preStatusRegion).not.toBeNull();
    expect(preStatusRegion?.getAttribute('aria-live')).toBe('polite');
    expect(preStatusRegion?.getAttribute('aria-atomic')).toBe('true');
    expect(preStatusRegion?.textContent?.trim()).toBe('');
    expect(preStatusRegion?.classList.contains('idle')).toBe(true);
    expect(preErrorRegion).not.toBeNull();
    expect(preErrorRegion?.textContent?.trim()).toBe('');
    expect(preErrorRegion?.classList.contains('idle')).toBe(true);

    // Clicking Resume populates the same polite status live region while in flight.
    page
      .shadowRoot!.querySelector<HTMLElement>(
        '.disconnected-overlay [data-testid="terminal-resume-btn"]'
      )!
      .click();
    await page.updateComplete;
    const statusEl = page.shadowRoot?.querySelector('.disconnected-overlay [role="status"]');
    expect(statusEl).toBe(preStatusRegion);
    expect(statusEl?.classList.contains('idle')).toBe(false);
    expect(statusEl?.getAttribute('aria-live')).toBe('polite');
    expect(statusEl?.textContent).toMatch(/resuming/i);
    expect(preErrorRegion?.textContent?.trim()).toBe('');
    expect(preErrorRegion?.classList.contains('idle')).toBe(true);

    // 503 populates the same inline role="alert" in overlay without duplicate toast.
    resolveStart(json({ error: { message: 'Broker unavailable' } }, 503));
    await vi.waitFor(() => {
      const errEl = page.shadowRoot?.querySelector(
        '.disconnected-overlay [data-testid="terminal-resume-error"]'
      );
      expect(errEl).toBe(preErrorRegion);
      expect(errEl?.classList.contains('idle')).toBe(false);
      expect(errEl?.textContent).toContain('Broker unavailable');
      expect(errEl?.getAttribute('role')).toBe('alert');
    });
    expect(preStatusRegion?.textContent?.trim()).toBe('');
    expect(preStatusRegion?.classList.contains('idle')).toBe(true);
    expect(showToast).not.toHaveBeenCalled();

    // Deleting the suspended agent removes the stale suspend hint and Resume button from overlay.
    page.session?.markUnavailable('agent-deleted', 'Agent was deleted.');
    await page.updateComplete;
    expect(page.shadowRoot?.querySelector('.disconnected-overlay')?.textContent).not.toContain(
      'Suspended by a user'
    );
    expect(
      page.shadowRoot?.querySelector('.disconnected-overlay [data-testid="terminal-resume-btn"]')
    ).toBeNull();
  });
});

describe('touch-to-wheel scrolling', () => {
  function touch(type: string, y: number, fingers = 1, x = 0): Event {
    const ev = new Event(type, { cancelable: true, bubbles: true });
    const list = Array.from({ length: fingers }, () => ({ clientX: x, clientY: y }));
    Object.defineProperty(ev, 'touches', { value: list });
    return ev;
  }

  /** The wheel events dispatched on the xterm element, which xterm.js reports. */
  function wheels(el: HTMLElement): WheelEvent[] {
    const seen: WheelEvent[] = [];
    el.addEventListener('wheel', (ev) => seen.push(ev));
    return seen;
  }

  it('turns a one-finger drag into wheel events only while mouse reporting is on', async () => {
    await mountConnected();
    const xt = terminal.instances[0];
    const el = xt.element!;
    Object.defineProperty(el, 'clientHeight', { value: 480 });
    const seen = wheels(el);

    // Mouse reporting off: xterm.js scrolls its own viewport.
    const untouched = touch('touchmove', 200);
    el.dispatchEvent(touch('touchstart', 300));
    el.dispatchEvent(untouched);
    expect(seen).toHaveLength(0);
    expect(untouched.defaultPrevented).toBe(false);
    expect(el.style.touchAction).toBe('');

    xt.modes.mouseTrackingMode = 'any';
    el.dispatchEvent(touch('touchstart', 300));
    // The browser must not pan vertically, but may still pan sideways and
    // pinch-zoom.
    expect(el.style.touchAction).toBe('pan-x pinch-zoom');
    const move = touch('touchmove', 250);
    el.dispatchEvent(move);
    expect(move.defaultPrevented).toBe(true);
    // The finger moved up 50px over 20px rows: two notches down.
    expect(seen.map((w) => [w.deltaY, w.deltaMode])).toEqual([
      [1, WheelEvent.DOM_DELTA_LINE],
      [1, WheelEvent.DOM_DELTA_LINE],
    ]);
    // The 10px left over carries into the next move; down is wheel-up.
    el.dispatchEvent(touch('touchmove', 280));
    expect(seen.slice(2).map((w) => w.deltaY)).toEqual([-1]);

    // A second finger is a pinch-zoom, which belongs to the browser.
    seen.length = 0;
    const pinch = touch('touchmove', 100, 2);
    el.dispatchEvent(pinch);
    el.dispatchEvent(touch('touchmove', 50));
    expect(seen).toHaveLength(0);
    expect(pinch.defaultPrevented).toBe(false);

    // The application turns mouse reporting off during a drag.
    el.dispatchEvent(touch('touchstart', 300));
    xt.modes.mouseTrackingMode = 'none';
    el.dispatchEvent(touch('touchmove', 200));
    expect(seen).toHaveLength(0);
    el.dispatchEvent(touch('touchend', 200, 0));
    expect(el.style.touchAction).toBe('');
  });

  it('leaves a horizontal drag to the browser, and takes a drag that starts vertical', async () => {
    await mountConnected();
    const xt = terminal.instances[0];
    const el = xt.element!;
    Object.defineProperty(el, 'clientHeight', { value: 480 });
    const seen = wheels(el);
    xt.modes.mouseTrackingMode = 'any';

    // Sideways first: the whole gesture is the browser's, also once it
    // turns vertical.
    el.dispatchEvent(touch('touchstart', 300, 1, 100));
    const sideways = touch('touchmove', 305, 1, 160);
    const thenDown = touch('touchmove', 400, 1, 160);
    el.dispatchEvent(sideways);
    el.dispatchEvent(thenDown);
    expect(seen).toHaveLength(0);
    expect(sideways.defaultPrevented).toBe(false);
    expect(thenDown.defaultPrevented).toBe(false);
    el.dispatchEvent(touch('touchend', 400, 0));

    // A move inside the slop decides nothing and is not consumed.
    el.dispatchEvent(touch('touchstart', 300, 1, 100));
    const tiny = touch('touchmove', 302, 1, 101);
    el.dispatchEvent(tiny);
    expect(tiny.defaultPrevented).toBe(false);
    expect(seen).toHaveLength(0);
    // Vertical first: it stays a scroll when the finger drifts sideways.
    const down = touch('touchmove', 345, 1, 104);
    const drift = touch('touchmove', 350, 1, 200);
    el.dispatchEvent(down);
    el.dispatchEvent(drift);
    expect(down.defaultPrevented).toBe(true);
    expect(drift.defaultPrevented).toBe(true);
    // 50px down over 20px rows: two notches up.
    expect(seen.map((w) => w.deltaY)).toEqual([-1, -1]);
  });

  it('removes its listeners when the terminal is disposed', async () => {
    await mountConnected();
    const xt = terminal.instances[0];
    const el = xt.element!;
    xt.modes.mouseTrackingMode = 'any';
    page.dispose();
    // Restore the terminal reference after dispose so this assertion tests
    // that the listeners were genuinely removed via AbortController.abort(),
    // rather than only observing the null-terminal guard in mouseActive().
    (page as unknown as { terminal: MockTerminal }).terminal = xt;
    const move = touch('touchmove', 100);
    el.dispatchEvent(touch('touchstart', 300));
    el.dispatchEvent(move);
    expect(move.defaultPrevented).toBe(false);
    expect(el.style.touchAction).toBe('');
  });
});

describe('touch key bar', () => {
  const keyBar = (): HTMLElement | null => page.shadowRoot!.querySelector<HTMLElement>('.key-bar');
  const keyGroup = (): HTMLElement | null =>
    page.shadowRoot!.querySelector<HTMLElement>('.key-bar[role="group"]');
  const toggle = (): HTMLButtonElement | null =>
    page.shadowRoot!.querySelector<HTMLButtonElement>('.key-bar-toggle');
  const key = (label: string): HTMLButtonElement =>
    page.shadowRoot!.querySelector<HTMLButtonElement>(`.key-bar button[aria-label^="${label}"]`)!;
  /** Data frames the pane sent over the PTY socket since the last clear. */
  const sent = (): string[] =>
    FakeSocket.instances[0].send.mock.calls
      .map(([frame]) => JSON.parse(frame as string) as { type: string; data?: string })
      .filter((frame) => frame.type === 'data')
      .map((frame) => atob(frame.data!));
  const press = async (label: string): Promise<void> => {
    key(label).click();
    await page.updateComplete;
  };
  /** A character typed on the on-screen keyboard reaches xterm's onData. */
  const type = (data: string): void => {
    terminal.instances[0].input(data);
  };

  /** Stubs the touch query; returns a function that flips it later. */
  function stubPointer(touch: boolean): {
    flip: (touch: boolean) => void;
    removeEventListener: ReturnType<typeof vi.fn>;
  } {
    const listeners: Array<() => void> = [];
    const removeEventListener = vi.fn((_type: string, listener: () => void) => {
      const idx = listeners.indexOf(listener);
      if (idx >= 0) listeners.splice(idx, 1);
    });
    const query = {
      media: '(hover: none) and (pointer: coarse)',
      matches: touch,
      addEventListener: (_type: string, listener: () => void): void => {
        listeners.push(listener);
      },
      removeEventListener,
    };
    vi.stubGlobal(
      'matchMedia',
      vi.fn(() => query)
    );
    return {
      flip: (next) => {
        query.matches = next;
        for (const listener of [...listeners]) listener();
      },
      removeEventListener,
    };
  }

  async function mountTouch(flagEnabled = true): Promise<(touch: boolean) => void> {
    window.__SCION_FEATURES__ = { 'web.terminal_key_bar': flagEnabled };
    const { flip } = stubPointer(true);
    await mountConnected();
    FakeSocket.instances[0].send.mockClear();
    return flip;
  }

  // happy-dom's localStorage is not functional in this setup; the pane keeps
  // the hidden preference there, so provide a minimal stub per test.
  beforeEach(() => {
    const store = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, String(v)),
      removeItem: (k: string) => void store.delete(k),
    });
  });

  afterEach(() => {
    delete window.__SCION_FEATURES__;
  });

  it('is absent, with no toggle, when the primary pointer is not touch', async () => {
    window.__SCION_FEATURES__ = { 'web.terminal_key_bar': true };
    stubPointer(false);
    await mountConnected();
    expect(keyBar()).toBeNull();
    expect(toggle()).toBeNull();
    type('c');
    expect(sent()).toContain('c');
  });

  it('is absent when the web.terminal_key_bar experiment is off, and appears when enabled', async () => {
    await mountTouch(false);
    expect(keyBar()).toBeNull();
    expect(toggle()).toBeNull();

    const { setFeatureFlag } = await import('../../utils/feature-flags.js');
    setFeatureFlag('web.terminal_key_bar', true);
    await page.updateComplete;
    expect(keyGroup()).not.toBeNull();
    expect(toggle()).not.toBeNull();
  });

  it('shows on a touch device with the toggle inside the key bar (not the toolbar) and remembers collapse', async () => {
    await mountTouch();
    expect(page.shadowRoot!.querySelector('.toolbar .key-bar-toggle')).toBeNull();
    expect(keyGroup()).not.toBeNull();
    expect(keyGroup()!.getAttribute('aria-label')).toBe('Terminal keys');
    expect(toggle()!.getAttribute('aria-label')).toBe('Hide terminal keys');
    expect(toggle()!.getAttribute('aria-expanded')).toBe('true');

    toggle()!.click();
    await page.updateComplete;
    expect(keyGroup()).toBeNull();
    expect(keyBar()!.classList.contains('collapsed')).toBe(true);
    expect(keyBar()!.querySelectorAll('button')).toHaveLength(1);
    expect(toggle()!.getAttribute('aria-label')).toBe('Show terminal keys');
    expect(toggle()!.getAttribute('aria-expanded')).toBe('false');
    expect(localStorage.getItem('scion-terminal-key-bar-hidden')).toBe('true');

    // A pane opened later starts hidden too.
    const other = document.createElement('scion-terminal-pane');
    document.body.append(other);
    expect((other as unknown as { keyBarHidden: boolean }).keyBarHidden).toBe(true);
    other.remove();

    toggle()!.click();
    await page.updateComplete;
    expect(keyGroup()).not.toBeNull();
    expect(toggle()!.getAttribute('aria-label')).toBe('Hide terminal keys');
    expect(localStorage.getItem('scion-terminal-key-bar-hidden')).toBeNull();
  });

  it("labels every key, and a text key's name starts with its visible text", async () => {
    await mountTouch();
    const buttons = [...keyBar()!.querySelectorAll('button')];
    expect(buttons.length).toBeGreaterThanOrEqual(9);
    for (const button of buttons) {
      const name = button.getAttribute('aria-label') ?? '';
      const text = button.textContent!.trim();
      expect(name).toBeTruthy();
      // Arrow glyphs and the Shift glyph are symbols, named in words.
      if (!/^[←↑↓→⇧]/.test(text)) expect(name.startsWith(text)).toBe(true);
    }
  });

  it("moves focus into this pane's terminal when another pane or an input has focus", async () => {
    await mountTouch();
    const xt = terminal.instances[0];
    // Another pane's terminal (split layout) or any input outside this pane.
    const other = document.createElement('input');
    document.body.append(other);
    try {
      other.focus();
      xt.focus.mockClear();
      await press('Ctrl');
      expect(xt.focus).toHaveBeenCalledTimes(1);
    } finally {
      other.remove();
    }

    // A focused button outside the pane takes no typed text, so no keyboard
    // is open and the bar key must not open one.
    const button = document.createElement('button');
    document.body.append(button);
    try {
      button.focus();
      expect(document.activeElement).toBe(button);
      xt.focus.mockClear();
      await press('PgUp');
      expect(xt.focus).not.toHaveBeenCalled();
    } finally {
      button.remove();
    }

    // A focused non-text input (checkbox, radio, range...) takes no typed text,
    // so no keyboard is open and the bar key must not open one.
    const checkbox = document.createElement('input');
    checkbox.type = 'checkbox';
    document.body.append(checkbox);
    try {
      checkbox.focus();
      expect(document.activeElement).toBe(checkbox);
      xt.focus.mockClear();
      await press('PgUp');
      expect(xt.focus).not.toHaveBeenCalled();
    } finally {
      checkbox.remove();
    }

    // Already focused in this pane: no focus call.
    const textarea = document.createElement('textarea');
    page.shadowRoot!.querySelector('.terminal-container')!.append(textarea);
    xt.textarea = textarea;
    textarea.focus();
    expect(page.shadowRoot!.activeElement).toBe(textarea);
    xt.focus.mockClear();
    await press('Esc');
    expect(xt.focus).not.toHaveBeenCalled();
  });

  it('leaves the keyboard closed: no focus move when nothing has focus', async () => {
    await mountTouch();
    (document.activeElement as HTMLElement | null)?.blur();
    expect([null, document.body]).toContain(document.activeElement);
    const xt = terminal.instances[0];
    xt.focus.mockClear();
    await press('PgUp');
    await press('Ctrl');
    expect(xt.focus).not.toHaveBeenCalled();
    expect(sent()).toEqual(['\x1b[5~']);
  });

  it('clears an armed modifier on reconnect, keeps a locked one', async () => {
    await mountTouch();
    const reconnect = async (): Promise<void> => {
      const socket = FakeSocket.instances.at(-1)!;
      socket.readyState = 3;
      socket.onclose?.({ code: 1006 });
      await page.updateComplete;
      const count = FakeSocket.instances.length;
      void page.session!.connect();
      await vi.waitFor(() => expect(FakeSocket.instances).toHaveLength(count + 1));
      FakeSocket.instances.at(-1)!.open();
      FakeSocket.instances.at(-1)!.data();
      await page.updateComplete;
    };
    await press('Ctrl');
    await reconnect();
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('false');
    await press('Ctrl');
    await press('Ctrl');
    await reconnect();
    expect(key('Ctrl').classList.contains('locked')).toBe(true);
  });

  it('Ctrl with the on-screen Backspace sends BS (0x08)', async () => {
    await mountTouch();
    await press('Ctrl');
    type('\x7f');
    type('\x7f');
    expect(sent()).toEqual(['\b', '\x7f']);
  });

  it('sends Esc, Tab, Shift+Tab and Page keys through xterm input', async () => {
    await mountTouch();
    await press('Esc');
    await press('Tab');
    await press('Shift Tab');
    await press('PgUp');
    await press('PgDn');
    expect(sent()).toEqual(['\x1b', '\t', '\x1b[Z', '\x1b[5~', '\x1b[6~']);
    // Through xterm's own input path, so it acts like a typed key.
    expect(terminal.instances[0].input).toHaveBeenCalledWith('\x1b');
  });

  it('sends arrows and Home/End in the current cursor mode (DECCKM)', async () => {
    await mountTouch();
    for (const label of ['Up arrow', 'Down arrow', 'Right arrow', 'Left arrow', 'Home', 'End'])
      await press(label);
    terminal.instances[0].modes.applicationCursorKeysMode = true;
    for (const label of ['Up arrow', 'Down arrow', 'Right arrow', 'Left arrow', 'Home', 'End'])
      await press(label);
    expect(sent()).toEqual([
      '\x1b[A',
      '\x1b[B',
      '\x1b[C',
      '\x1b[D',
      '\x1b[H',
      '\x1b[F',
      '\x1bOA',
      '\x1bOB',
      '\x1bOC',
      '\x1bOD',
      '\x1bOH',
      '\x1bOF',
    ]);
  });

  it('sticky Ctrl maps the next typed character to its control code, then clears', async () => {
    await mountTouch();
    await press('Ctrl');
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('true');
    expect(key('Ctrl').classList.contains('armed')).toBe(true);
    type('c');
    await page.updateComplete;
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('false');
    type('c');
    await press('Ctrl');
    type('[');
    expect(sent()).toEqual(['\x03', 'c', '\x1b']);
  });

  it('sticky Ctrl applies to bar keys too: modified arrows and a bar character', async () => {
    await mountTouch();
    terminal.instances[0].modes.applicationCursorKeysMode = true;
    await press('Ctrl');
    await press('Up arrow');
    await press('Up arrow');
    await press('Alt');
    await press('/');
    expect(sent()).toEqual(['\x1b[1;5A', '\x1bOA', '\x1b/']);
  });

  it('tapping Ctrl twice locks it until it is tapped again', async () => {
    await mountTouch();
    await press('Ctrl');
    await press('Ctrl');
    expect(key('Ctrl').classList.contains('locked')).toBe(true);
    expect(key('Ctrl').getAttribute('aria-label')).toBe('Ctrl (Control), locked');
    type('a');
    type('e');
    await press('Ctrl');
    type('a');
    expect(sent()).toEqual(['\x01', '\x05', 'a']);
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('false');
  });

  it('sticky Alt prefixes ESC; a terminal reply (ESC first) leaves it armed', async () => {
    await mountTouch();
    await press('Alt');
    type('\x1b[1;1R');
    type('b');
    type('b');
    expect(sent()).toEqual(['\x1b[1;1R', '\x1bb', 'b']);
  });

  it('a multi-character input (paste, dictation, IME word) uses up an armed Ctrl', async () => {
    await mountTouch();
    await press('Ctrl');
    type('ls');
    type(' ');
    // Locked stays locked across it.
    await press('Ctrl');
    await press('Ctrl');
    type('ls');
    type('c');
    expect(sent()).toEqual(['ls', ' ', 'ls', '\x03']);
  });

  it('clears an armed modifier when the touch query stops matching', async () => {
    const flip = await mountTouch();
    await press('Ctrl');
    flip(false);
    await page.updateComplete;
    expect(keyBar()).toBeNull();
    flip(true);
    await page.updateComplete;
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('false');
    type('c');
    expect(sent()).toEqual(['c']);
  });

  it('hiding the bar or the pane clears an armed modifier', async () => {
    await mountTouch();
    await press('Ctrl');
    toggle()!.click();
    await page.updateComplete;
    toggle()!.click();
    await page.updateComplete;
    // The bar is back and Ctrl is off: hiding it cleared the modifier.
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('false');
    type('c');
    await press('Ctrl');
    page.setVisible(false);
    page.setVisible(true);
    await page.updateComplete;
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('false');
    type('c');
    expect(sent()).toEqual(['c', 'c']);
  });

  it('does not take focus: mousedown is prevented, pointerdown is not (WebKit drops the click)', async () => {
    await mountTouch();
    terminal.instances[0].blur.mockClear();
    for (const target of [key('Esc'), key('Ctrl'), toggle()!]) {
      for (const type of ['mousedown', 'pointerdown']) {
        const event = new Event(type, { bubbles: true, cancelable: true, composed: true });
        target.dispatchEvent(event);
        expect(event.defaultPrevented).toBe(type === 'mousedown');
      }
    }
    await press('Esc');
    expect(terminal.instances[0].blur).not.toHaveBeenCalled();
  });

  it('disables all bar keys while disconnected without moving focus or changing modifier state', async () => {
    await mountTouch();
    await press('Ctrl');
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('true');
    expect(key('Alt').getAttribute('aria-pressed')).toBe('false');

    FakeSocket.instances[0].onclose?.({ code: 1006 });
    await page.updateComplete;
    // aria-disabled, not disabled: a disabled button may not dispatch the
    // mousedown that keepFocus prevents, and the tap would close the keyboard.
    for (const label of ['Esc', 'Ctrl', 'Alt']) {
      expect(key(label).getAttribute('aria-disabled')).toBe('true');
      expect(key(label).disabled).toBe(false);
    }

    const other = document.createElement('input');
    document.body.append(other);
    try {
      other.focus();
      terminal.instances[0].focus.mockClear();
      await press('Esc');
      await press('Ctrl');
      await press('Alt');
      expect(sent()).toEqual([]);
      expect(terminal.instances[0].focus).not.toHaveBeenCalled();
      expect(key('Ctrl').getAttribute('aria-pressed')).toBe('true');
      expect(key('Ctrl').classList.contains('locked')).toBe(false);
      expect(key('Alt').getAttribute('aria-pressed')).toBe('false');
    } finally {
      other.remove();
    }

    // Typed character while disconnected must also leave an armed modifier alone.
    type('c');
    await page.updateComplete;
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('true');
  });

  it('a pane shown again picks up a toggle made in another pane', async () => {
    await mountTouch();
    page.setVisible(false);
    localStorage.setItem('scion-terminal-key-bar-hidden', 'true');
    page.setVisible(true);
    await page.updateComplete;
    expect(keyGroup()).toBeNull();
    expect(toggle()!.getAttribute('aria-expanded')).toBe('false');
  });

  it('uses up an armed modifier when the tab goes to the background, keeps a locked one', async () => {
    await mountTouch();
    await press('Ctrl');
    await press('Alt');
    await press('Alt');
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    try {
      document.dispatchEvent(new Event('visibilitychange'));
    } finally {
      hidden.mockRestore();
    }
    await page.updateComplete;
    expect(key('Ctrl').getAttribute('aria-pressed')).toBe('false');
    expect(key('Alt').getAttribute('aria-pressed')).toBe('true');
  });

  it('cleans up key-bar listeners on disconnect/dispose without leaking across re-mount', async () => {
    window.__SCION_FEATURES__ = { 'web.terminal_key_bar': true };
    const { removeEventListener } = stubPointer(true);
    const removeWindowSpy = vi.spyOn(window, 'removeEventListener');
    try {
      await mountConnected();
      page.dispose();
      page.remove();
      expect(removeEventListener).toHaveBeenCalledWith('change', expect.any(Function));
      expect(removeWindowSpy).toHaveBeenCalledWith(
        'scion-feature-flags-changed',
        expect.any(Function)
      );
    } finally {
      removeWindowSpy.mockRestore();
    }
  });
});

describe('Terminal help overlay (ptone/scion#383)', () => {
  function helpButton(): HTMLButtonElement | null {
    return (
      page.shadowRoot?.querySelector<HTMLButtonElement>('[data-testid="terminal-help-btn"]') ?? null
    );
  }

  function helpDialog(): HTMLElement | null {
    return page.shadowRoot?.querySelector<HTMLElement>('sl-dialog.terminal-help-dialog') ?? null;
  }

  it('renders a help button in the toolbar and keeps the dialog closed initially', async () => {
    await mountConnected();
    const btn = helpButton();
    expect(btn).not.toBeNull();
    expect(btn?.getAttribute('aria-label')).toBe('Terminal help');
    expect(btn?.getAttribute('aria-haspopup')).toBe('dialog');
    expect(btn?.querySelector('sl-icon')?.getAttribute('name')).toBe('question-circle');
    expect(helpDialog()).toBeNull();
  });

  it('opens the help dialog on button click, dispatches dialog-open event, and renders accurate help content', async () => {
    await mountConnected();
    const events: Event[] = [];
    const onOpen = (e: Event) => events.push(e);
    document.addEventListener(TERMINAL_PANE_DIALOG_OPEN_EVENT, onOpen);
    try {
      helpButton()!.click();
      await page.updateComplete;

      const dialog = helpDialog();
      expect(dialog).not.toBeNull();
      expect(dialog?.hasAttribute('open')).toBe(true);
      expect(dialog?.getAttribute('label')).toBe('Terminal Help');
      expect(events).toHaveLength(1);

      const text = dialog?.textContent ?? '';
      // Switching views & windows
      expect(text).toContain('Agent');
      expect(text).toContain('Shell');
      expect(text).toContain('Ctrl+B A');
      expect(text).toContain('Ctrl+B S');
      expect(text).toContain('Ctrl+1');
      expect(text).toContain('Console, Chat, and Terminals');
      expect(text).not.toContain('Dashboard');
      // Text selection & tmux copy-mode
      expect(text).toContain('Shift');
      expect(text).toContain('copy-mode');
      expect(text).toContain('Ctrl+B [');
      expect(text).toContain('Ctrl+B m');
      // Keyboard shortcuts
      expect(text).toContain('Shift+Enter');
      expect(text).toContain('Ctrl+Shift+C');
      expect(text).toContain('Ctrl+Shift+V');
      expect(text).toContain('Ctrl+K');
    } finally {
      document.removeEventListener(TERMINAL_PANE_DIALOG_OPEN_EVENT, onOpen);
    }
  });

  it('closes the help dialog via the footer Close button and returns focus to the terminal', async () => {
    await mountConnected();
    helpButton()!.click();
    await page.updateComplete;
    expect(helpDialog()).not.toBeNull();

    const latestTerm = terminal.instances.at(-1)!;
    latestTerm.focus.mockClear();

    const closeBtn = helpDialog()!.querySelector<HTMLElement>('sl-button[slot="footer"]');
    expect(closeBtn).not.toBeNull();
    closeBtn!.dispatchEvent(new Event('click', { bubbles: true, composed: true }));
    await page.updateComplete;

    expect(helpDialog()).toBeNull();
    expect(latestTerm.focus).toHaveBeenCalledTimes(1);
  });

  it('closes on sl-request-close from the dialog itself and ignores bubbled child events', async () => {
    await mountConnected();
    helpButton()!.click();
    await page.updateComplete;
    const dialog = helpDialog()!;
    expect(dialog).not.toBeNull();

    // Bubbled event from a nested element must be ignored.
    const child = dialog.querySelector('h3')!;
    child.dispatchEvent(new CustomEvent('sl-request-close', { bubbles: true, composed: true }));
    await page.updateComplete;
    expect(helpDialog()).not.toBeNull();

    // Event directly on the dialog closes it.
    dialog.dispatchEvent(new CustomEvent('sl-request-close', { bubbles: true, composed: true }));
    await page.updateComplete;
    expect(helpDialog()).toBeNull();
  });

  it('opens the help dialog from the toolbar overflow menu', async () => {
    await mountConnected();
    const menu = page.shadowRoot?.querySelector('sl-dropdown.toolbar-overflow sl-menu');
    expect(menu?.querySelector('sl-menu-item[value="help"]')).not.toBeNull();

    menu!.dispatchEvent(new CustomEvent('sl-select', { detail: { item: { value: 'help' } } }));
    await page.updateComplete;
    expect(helpDialog()).not.toBeNull();
  });

  it('renders and closes the help dialog from phone-chrome overflow in the loading branch', async () => {
    await mountConnected();
    const internal = page as unknown as { loading: boolean; phoneChrome: boolean };
    internal.phoneChrome = true;
    internal.loading = true;
    await page.updateComplete;

    const menu = page.shadowRoot?.querySelector('sl-dropdown.toolbar-overflow sl-menu') ?? null;
    expect(menu).not.toBeNull();
    expect(menu!.querySelector('sl-menu-item[value="help"]')).not.toBeNull();

    menu!.dispatchEvent(new CustomEvent('sl-select', { detail: { item: { value: 'help' } } }));
    await page.updateComplete;
    expect(helpDialog()).not.toBeNull();

    helpDialog()!
      .querySelector<HTMLElement>('sl-button[slot="footer"]')!
      .dispatchEvent(new Event('click', { bubbles: true, composed: true }));
    await page.updateComplete;
    expect(helpDialog()).toBeNull();
  });

  it('renders and closes the help dialog from phone-chrome overflow in the error branch', async () => {
    await mountConnected();
    const internal = page as unknown as {
      phoneChrome: boolean;
      terminal: unknown;
      error: string | null;
    };
    const realTerminal = internal.terminal;
    Object.defineProperty(page, 'session', {
      configurable: true,
      get: () => ({ state: { agentId, error: 'Agent stopped' } }),
    });
    try {
      internal.phoneChrome = true;
      internal.terminal = null;
      internal.error = 'Agent stopped';
      page.requestUpdate();
      await page.updateComplete;

      expect(page.shadowRoot?.querySelector('.error-state')).not.toBeNull();
      const menu = page.shadowRoot?.querySelector('sl-dropdown.toolbar-overflow sl-menu') ?? null;
      expect(menu).not.toBeNull();
      expect(menu!.querySelector('sl-menu-item[value="help"]')).not.toBeNull();

      menu!.dispatchEvent(new CustomEvent('sl-select', { detail: { item: { value: 'help' } } }));
      await page.updateComplete;
      expect(helpDialog()).not.toBeNull();

      helpDialog()!
        .querySelector<HTMLElement>('sl-button[slot="footer"]')!
        .dispatchEvent(new Event('click', { bubbles: true, composed: true }));
      await page.updateComplete;
      expect(helpDialog()).toBeNull();
    } finally {
      internal.terminal = realTerminal;
      delete (page as unknown as { session?: unknown }).session;
    }
  });
});

describe('tmux copy-mode jump-to-live affordance (ptone/scion#9407)', () => {
  const jumpButton = (): HTMLButtonElement | null =>
    page.shadowRoot?.querySelector<HTMLButtonElement>('[data-testid="terminal-jump-to-live"]') ??
    null;

  function setCopyModeBadge(term: MockTerminal, badge: string): void {
    const start = term.cols - badge.length;
    const padded = ' '.repeat(start) + badge;
    term.setRow0(padded, { bufferType: 'alternate', styledAt: start });
    term.emitWriteParsed();
  }

  it('is hidden in live mode and appears when tmux copy-mode is active', async () => {
    await mountConnected();
    const term = terminal.instances[0];
    expect(jumpButton()).toBeNull();

    setCopyModeBadge(term, '[5/22]');
    await page.updateComplete;

    const btn = jumpButton();
    expect(btn).not.toBeNull();
    expect(btn!.tagName).toBe('BUTTON');
    expect(btn!.type).toBe('button');
    // Accessible name starts with the visible text ("Jump to live")
    expect(btn!.textContent?.trim()).toContain('Jump to live');
    const ariaLabel = btn!.getAttribute('aria-label') ?? btn!.textContent?.trim() ?? '';
    expect(ariaLabel.startsWith('Jump to live')).toBe(true);
    // Decorative icon hidden from screen readers
    expect(btn!.querySelector('sl-icon')?.getAttribute('aria-hidden')).toBe('true');
    // Container is a polite status live region
    const banner = btn!.closest('.copy-mode-banner');
    expect(banner?.getAttribute('role')).toBe('status');
    expect(banner?.getAttribute('aria-live')).toBe('polite');
  });

  it('does not show for plain unstyled [offset/total] text in normal output', async () => {
    await mountConnected();
    const term = terminal.instances[0];
    const badge = '[5/22]';
    term.setRow0(' '.repeat(term.cols - badge.length) + badge, { bufferType: 'alternate' });
    term.emitWriteParsed();
    await page.updateComplete;

    expect(jumpButton()).toBeNull();
  });

  it('clicking Jump to live sends q to exit copy-mode, hides the affordance, and focuses the terminal', async () => {
    await mountConnected();
    const term = terminal.instances[0];
    const socket = FakeSocket.instances[0];

    setCopyModeBadge(term, '[12/40]');
    await page.updateComplete;
    const btn = jumpButton();
    expect(btn).not.toBeNull();

    socket.send.mockClear();
    term.focus.mockClear();
    btn!.click();
    await page.updateComplete;

    const sentPayloads = socket.send.mock.calls.map(
      ([raw]) => JSON.parse(raw as string) as unknown
    );
    expect(sentPayloads).toContainEqual({ type: 'data', data: btoa('q') });
    expect(jumpButton()).toBeNull();
    expect(term.focus).toHaveBeenCalledTimes(1);
  });

  it('rapid double-click on Jump to live before re-render sends q only once', async () => {
    await mountConnected();
    const term = terminal.instances[0];
    const socket = FakeSocket.instances[0];

    setCopyModeBadge(term, '[12/40]');
    await page.updateComplete;
    const btn = jumpButton();
    expect(btn).not.toBeNull();

    socket.send.mockClear();
    btn!.click();
    btn!.click();
    await page.updateComplete;

    const sentPayloads = socket.send.mock.calls.map(
      ([raw]) => JSON.parse(raw as string) as { type: string; data?: string }
    );
    expect(sentPayloads).toEqual([{ type: 'data', data: btoa('q') }]);
    expect(jumpButton()).toBeNull();
  });

  it('clicking Jump to live after copy-mode has already exited in the buffer sends nothing', async () => {
    await mountConnected();
    const term = terminal.instances[0];
    const socket = FakeSocket.instances[0];

    setCopyModeBadge(term, '[12/40]');
    await page.updateComplete;
    const btn = jumpButton();
    expect(btn).not.toBeNull();

    // Underlying buffer exited copy-mode before Lit unmounted the button.
    term.setRow0('user@host:~$ ', { bufferType: 'alternate' });
    socket.send.mockClear();
    term.focus.mockClear();
    btn!.click();
    await page.updateComplete;

    expect(socket.send).not.toHaveBeenCalled();
    expect(term.focus).not.toHaveBeenCalled();
    expect(jumpButton()).toBeNull();
  });

  it('hides automatically when tmux exits copy-mode (e.g. q/Esc or message delivery)', async () => {
    await mountConnected();
    const term = terminal.instances[0];

    setCopyModeBadge(term, '[3/15]');
    await page.updateComplete;
    expect(jumpButton()).not.toBeNull();

    // Tmux redraws live pane without the copy-mode badge
    term.setRow0('user@host:~$ ', { bufferType: 'alternate' });
    term.emitWriteParsed();
    await page.updateComplete;

    expect(jumpButton()).toBeNull();
  });

  it('hides when the terminal session disconnects', async () => {
    await mountConnected();
    const term = terminal.instances[0];
    const socket = FakeSocket.instances[0];

    setCopyModeBadge(term, '[2/10]');
    await page.updateComplete;
    expect(jumpButton()).not.toBeNull();

    socket.onclose?.({ code: 1006 });
    await page.updateComplete;

    expect(jumpButton()).toBeNull();
  });

  it('clears stale copy-mode state across reconnect/reset and re-detects after redraw', async () => {
    await mountConnected();
    const term = terminal.instances[0];
    const firstSocket = FakeSocket.instances[0];

    setCopyModeBadge(term, '[4/20]');
    await page.updateComplete;
    expect(jumpButton()).not.toBeNull();

    firstSocket.readyState = 3;
    firstSocket.onclose?.({ code: 1006 });
    await page.updateComplete;
    expect(jumpButton()).toBeNull();

    const beforeCount = FakeSocket.instances.length;
    void page.session!.connect();
    await vi.waitFor(() => expect(FakeSocket.instances).toHaveLength(beforeCount + 1));
    const reconnected = FakeSocket.instances.at(-1)!;
    reconnected.open();
    reconnected.data();
    await page.updateComplete;

    expect(term.reset).toHaveBeenCalled();
    expect(jumpButton()).toBeNull();

    // Tmux redraws the copy-mode badge on the reconnected session.
    setCopyModeBadge(term, '[4/20]');
    await page.updateComplete;
    expect(jumpButton()).not.toBeNull();
  });

  it('sends plain q (or nothing if copy-mode exited) while sticky Ctrl/Alt touch modifiers are armed', async () => {
    window.__SCION_FEATURES__ = { 'web.terminal_key_bar': true };
    const store = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, String(v)),
      removeItem: (k: string) => void store.delete(k),
    });
    vi.stubGlobal(
      'matchMedia',
      vi.fn(() => ({
        media: '(hover: none) and (pointer: coarse)',
        matches: true,
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
      }))
    );

    try {
      await mountConnected();
      const term = terminal.instances[0];
      const socket = FakeSocket.instances[0];

      const ctrlBtn = page.shadowRoot!.querySelector<HTMLButtonElement>(
        '.key-bar button[aria-label^="Ctrl"]'
      )!;
      const altBtn = page.shadowRoot!.querySelector<HTMLButtonElement>(
        '.key-bar button[aria-label^="Alt"]'
      )!;
      ctrlBtn.click();
      altBtn.click();
      await page.updateComplete;
      expect(ctrlBtn.getAttribute('aria-pressed')).toBe('true');
      expect(altBtn.getAttribute('aria-pressed')).toBe('true');

      setCopyModeBadge(term, '[8/30]');
      await page.updateComplete;
      socket.send.mockClear();
      jumpButton()!.click();
      await page.updateComplete;

      const sentPayloads = socket.send.mock.calls.map(
        ([raw]) => JSON.parse(raw as string) as { type: string; data?: string }
      );
      expect(sentPayloads).toEqual([{ type: 'data', data: btoa('q') }]);
      expect(jumpButton()).toBeNull();

      // With modifiers still armed, clicking after copy-mode already exited sends nothing.
      setCopyModeBadge(term, '[2/10]');
      await page.updateComplete;
      expect(ctrlBtn.getAttribute('aria-pressed')).toBe('true');
      expect(altBtn.getAttribute('aria-pressed')).toBe('true');
      term.setRow0('user@host:~$ ', { bufferType: 'alternate' });
      socket.send.mockClear();
      jumpButton()!.click();
      await page.updateComplete;

      expect(socket.send).not.toHaveBeenCalled();
      expect(jumpButton()).toBeNull();
    } finally {
      delete window.__SCION_FEATURES__;
    }
  });
});

describe('Exposed port links capability gate (ptone/scion#2939)', () => {
  async function mountAgentWithPorts(overrides: Record<string, unknown>): Promise<void> {
    page.dispose();
    page.remove();
    FakeSocket.instances = [];
    FakeEventSource.instances = [];
    terminal.instances.length = 0;
    frames = [];

    fetcher.mockImplementation(() =>
      Promise.resolve(
        json({
          id: agentId,
          name: 'test',
          phase: 'running',
          exposedPorts: [{ port: 8080, label: 'web' }, { port: 3000 }],
          ...overrides,
        })
      )
    );

    registry = new TerminalSessionRegistry(
      { hubUrl: window.location.origin, accountId: 'account-1' },
      zeroJitter
    );
    page = document.createElement('scion-terminal-pane');
    page.open(registry, agentId);
    await mountConnected();
  }

  it('preserves _capabilities from the agent fetch and shows port links when port_access is granted', async () => {
    await mountAgentWithPorts({ _capabilities: { actions: ['read', 'attach', 'port_access'] } });

    const internal = page as unknown as {
      agent: { _capabilities?: { actions: string[] } } | null;
    };
    expect(internal.agent?._capabilities).toEqual({
      actions: ['read', 'attach', 'port_access'],
    });

    const links = Array.from(page.shadowRoot!.querySelectorAll<HTMLAnchorElement>('a.port-btn'));
    expect(links.map((a) => a.getAttribute('href'))).toEqual([
      `/api/v1/agents/${agentId}/ports/8080/proxy/`,
      `/api/v1/agents/${agentId}/ports/3000/proxy/`,
    ]);
    const overflowPorts = Array.from(
      page.shadowRoot!.querySelectorAll('sl-dropdown.toolbar-overflow sl-menu-item[value^="port:"]')
    ).map((el) => el.getAttribute('value'));
    expect(overflowPorts).toEqual(['port:8080', 'port:3000']);
  });

  it('renders the ports dropdown for 4+ ports when port_access is granted', async () => {
    await mountAgentWithPorts({
      exposedPorts: [3000, 3001, 3002, 3003].map((port) => ({ port })),
      _capabilities: { actions: ['read', 'attach', 'port_access'] },
    });

    expect(page.shadowRoot!.querySelector('.port-dropdown-trigger')).not.toBeNull();
    expect(page.shadowRoot!.querySelectorAll('.port-dropdown-menu a')).toHaveLength(4);
  });

  it('hides port links and overflow port items when port_access is missing', async () => {
    await mountAgentWithPorts({ _capabilities: { actions: ['read', 'attach'] } });

    const internal = page as unknown as {
      agent: { _capabilities?: { actions: string[] } } | null;
    };
    expect(internal.agent?._capabilities).toEqual({ actions: ['read', 'attach'] });

    expect(page.shadowRoot!.querySelectorAll('a.port-btn')).toHaveLength(0);
    expect(page.shadowRoot!.querySelector('.port-dropdown')).toBeNull();
    expect(
      page.shadowRoot!.querySelectorAll('sl-dropdown.toolbar-overflow sl-menu-item[value^="port:"]')
    ).toHaveLength(0);
  });

  it('hides the 4+ ports dropdown when port_access is missing', async () => {
    await mountAgentWithPorts({
      exposedPorts: [3000, 3001, 3002, 3003].map((port) => ({ port })),
      _capabilities: { actions: ['read', 'attach'] },
    });

    expect(page.shadowRoot!.querySelector('.port-dropdown')).toBeNull();
    expect(page.shadowRoot!.querySelectorAll('a.port-btn')).toHaveLength(0);
  });

  it('fails closed when _capabilities is absent from the fetched agent', async () => {
    await mountAgentWithPorts({});

    expect(page.shadowRoot!.querySelectorAll('a.port-btn')).toHaveLength(0);
    expect(page.shadowRoot!.querySelector('.port-dropdown')).toBeNull();
    expect(
      page.shadowRoot!.querySelectorAll('sl-dropdown.toolbar-overflow sl-menu-item[value^="port:"]')
    ).toHaveLength(0);

    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null);
    try {
      const menu = page.shadowRoot!.querySelector('sl-dropdown.toolbar-overflow sl-menu')!;
      menu.dispatchEvent(
        new CustomEvent('sl-select', { detail: { item: { value: 'port:8080' } } })
      );
      expect(openSpy).not.toHaveBeenCalled();
    } finally {
      openSpy.mockRestore();
    }
  });
});

describe('Text selection hint (ptone/scion#7577)', () => {
  const STORAGE_KEY = 'scion-terminal-selection-hint-dismissed';
  let store: Map<string, string>;
  let originalPlatformDescriptor: PropertyDescriptor | undefined;
  let originalUaDataDescriptor: PropertyDescriptor | undefined;

  function hintBar(): HTMLElement | null {
    return (
      page.shadowRoot?.querySelector<HTMLElement>('[data-testid="terminal-selection-hint"]') ?? null
    );
  }

  function dismissButton(): HTMLButtonElement | null {
    return (
      page.shadowRoot?.querySelector<HTMLButtonElement>(
        '[data-testid="terminal-selection-hint-dismiss"]'
      ) ?? null
    );
  }

  function setPlatform(platform: string): void {
    Object.defineProperty(navigator, 'userAgentData', {
      configurable: true,
      value: undefined,
    });
    Object.defineProperty(navigator, 'platform', {
      configurable: true,
      value: platform,
    });
  }

  beforeEach(() => {
    store = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, String(v)),
      removeItem: (k: string) => void store.delete(k),
    });
    originalPlatformDescriptor = Object.getOwnPropertyDescriptor(navigator, 'platform');
    originalUaDataDescriptor = Object.getOwnPropertyDescriptor(navigator, 'userAgentData');
    setPlatform('Linux x86_64');
  });

  afterEach(() => {
    if (originalPlatformDescriptor) {
      Object.defineProperty(navigator, 'platform', originalPlatformDescriptor);
    } else {
      delete (navigator as unknown as Record<string, unknown>).platform;
    }
    if (originalUaDataDescriptor) {
      Object.defineProperty(navigator, 'userAgentData', originalUaDataDescriptor);
    } else {
      delete (navigator as unknown as Record<string, unknown>).userAgentData;
    }
  });

  it('renders the Shift+drag selection hint below the terminal on non-macOS platforms', async () => {
    await mountConnected();
    const hint = hintBar();
    expect(hint).not.toBeNull();
    expect(hint!.textContent).toContain('Shift+drag to select text');
    expect(hint!.textContent).not.toContain('Option');

    const btn = dismissButton();
    expect(btn).not.toBeNull();
    expect(btn!.getAttribute('aria-label')).toBe('Dismiss selection hint');
    expect(btn!.querySelector('sl-icon')?.getAttribute('name')).toBe('x-lg');
  });

  it('includes the Option+drag note on macOS platforms', async () => {
    setPlatform('MacIntel');
    await mountConnected();
    const hint = hintBar();
    expect(hint).not.toBeNull();
    expect(hint!.textContent).toContain('Shift+drag');
    expect(hint!.textContent).toContain('Option+drag');
    expect(hint!.textContent).toContain('select text');
  });

  it('dismisses the hint, persists dismissal in localStorage, and syncs across panes', async () => {
    await mountConnected();
    expect(hintBar()).not.toBeNull();

    // Pressing mousedown on the dismiss button prevents stealing focus from xterm.
    const downEvent = new MouseEvent('mousedown', { bubbles: true, cancelable: true });
    dismissButton()!.dispatchEvent(downEvent);
    expect(downEvent.defaultPrevented).toBe(true);

    dismissButton()!.click();
    await page.updateComplete;
    expect(hintBar()).toBeNull();
    expect(localStorage.getItem(STORAGE_KEY)).toBe('true');

    // A newly mounted pane starts dismissed once past the loading state.
    const other = document.createElement('scion-terminal-pane') as unknown as HTMLElement & {
      loading: boolean;
      updateComplete: Promise<boolean>;
    };
    document.body.append(other);
    other.loading = false;
    await other.updateComplete;
    expect(other.shadowRoot?.querySelector('.terminal-wrapper')).not.toBeNull();
    expect(
      other.shadowRoot?.querySelector('[data-testid="terminal-selection-hint"]') ?? null
    ).toBeNull();
    other.remove();

    // A retained pane re-read on setVisible(true) also picks up dismissal.
    store.delete(STORAGE_KEY);
    page.setVisible(true);
    await page.updateComplete;
    expect(hintBar()).not.toBeNull();

    store.set(STORAGE_KEY, 'true');
    page.setVisible(true);
    await page.updateComplete;
    expect(hintBar()).toBeNull();
  });

  it('does not render the hint in loading state', async () => {
    await mountConnected();
    const internal = page as unknown as { loading: boolean };
    internal.loading = true;
    await page.updateComplete;
    expect(hintBar()).toBeNull();
  });

  it('handles unavailable localStorage without throwing', async () => {
    vi.stubGlobal('localStorage', {
      getItem: () => {
        throw new Error('SecurityError');
      },
      setItem: () => {
        throw new Error('SecurityError');
      },
      removeItem: () => {
        throw new Error('SecurityError');
      },
    });
    await mountConnected();
    expect(hintBar()).not.toBeNull();
    expect(() => dismissButton()!.click()).not.toThrow();
    await page.updateComplete;
    expect(hintBar()).toBeNull();
  });

  it('does not render the hint on touch-primary devices and reacts when pointer modality changes', async () => {
    const listeners = new Set<() => void>();
    const mql = {
      matches: true,
      media: '(hover: none) and (pointer: coarse)',
      addEventListener: (_: string, fn: () => void) => void listeners.add(fn),
      removeEventListener: (_: string, fn: () => void) => void listeners.delete(fn),
    };
    const matchMediaSpy = vi
      .spyOn(window, 'matchMedia')
      .mockReturnValue(mql as unknown as MediaQueryList);
    try {
      await mountConnected();
      expect(page.shadowRoot?.querySelector('.terminal-wrapper')).not.toBeNull();
      expect(hintBar()).toBeNull();

      // Attaching a trackpad/mouse flips the query to desktop and shows the hint.
      mql.matches = false;
      for (const fn of listeners) fn();
      await page.updateComplete;
      expect(hintBar()).not.toBeNull();
    } finally {
      matchMediaSpy.mockRestore();
    }
  });

  it('immediately hides the hint in simultaneously visible sibling split panes on dismiss', async () => {
    await mountConnected();
    expect(page.shadowRoot?.querySelector('.terminal-wrapper')).not.toBeNull();
    expect(hintBar()).not.toBeNull();

    const sibling = document.createElement('scion-terminal-pane') as unknown as HTMLElement & {
      loading: boolean;
      updateComplete: Promise<boolean>;
    };
    document.body.append(sibling);
    try {
      sibling.loading = false;
      await sibling.updateComplete;
      expect(sibling.shadowRoot?.querySelector('.terminal-wrapper')).not.toBeNull();
      expect(
        sibling.shadowRoot?.querySelector('[data-testid="terminal-selection-hint"]') ?? null
      ).not.toBeNull();

      // Dismissing in one pane updates the already-visible sibling immediately.
      dismissButton()!.click();
      await page.updateComplete;
      await sibling.updateComplete;
      expect(hintBar()).toBeNull();
      expect(
        sibling.shadowRoot?.querySelector('[data-testid="terminal-selection-hint"]') ?? null
      ).toBeNull();
    } finally {
      sibling.remove();
    }
  });
});

describe('suspended agent Option A snapshot pane in terminal pane (#12912)', () => {
  const projectId = 'proj-underlay-1';
  const screenUrl = `/api/v1/projects/${projectId}/agents/${agentId}/screen`;
  const sampleScreen = {
    agentId,
    content: '\x1b[32mPASS\x1b[0m synthetic build output\nready\n',
    capturedAt: '2026-11-21T10:04:05Z',
    truncated: false,
    phase: 'suspended',
  };

  function setupSuspendedWithScreen(
    options: {
      agentOverrides?: Record<string, unknown>;
      screenResponse?: () => Response;
    } = {}
  ) {
    page.dispose();
    page.remove();
    FakeSocket.instances = [];
    FakeEventSource.instances = [];
    terminal.instances.length = 0;

    const suspendedAgent = {
      id: agentId,
      projectId,
      name: 'test-agent',
      phase: 'suspended',
      suspendReason: 'idle',
      _capabilities: { actions: ['read', 'lifecycle', 'attach'] },
      ...options.agentOverrides,
    };

    fetcher.mockImplementation((url, init) => {
      const href = requestUrl(url);
      if (href.endsWith('/screen')) {
        return Promise.resolve(
          options.screenResponse ? options.screenResponse() : json(sampleScreen)
        );
      }
      if (href.endsWith(`/api/v1/agents/${agentId}/start`) && init?.method === 'POST') {
        return Promise.resolve(json({ ...suspendedAgent, phase: 'starting' }));
      }
      if (href.endsWith(`/api/v1/agents/${agentId}`)) {
        return Promise.resolve(json(suspendedAgent));
      }
      return Promise.resolve(json({ ok: true }));
    });

    registry = new TerminalSessionRegistry(
      { hubUrl: window.location.origin, accountId: 'account-1' },
      zeroJitter
    );
    page = document.createElement('scion-terminal-pane');
    page.open(registry, agentId);
    document.body.append(page);
    return suspendedAgent;
  }

  it('shows slim amber top banner with snapshot pill, truncated badge, and full-contrast read-only pane', async () => {
    setupSuspendedWithScreen({
      screenResponse: () => json({ ...sampleScreen, truncated: true }),
    });

    await vi.waitFor(() => {
      const screenEl = page.shadowRoot?.querySelector(
        '.error-state scion-agent-suspend-screen[variant="pane"]'
      );
      expect(screenEl).not.toBeNull();
      expect(
        screenEl?.shadowRoot?.querySelector('[data-testid="suspend-screen-pane"]')
      ).not.toBeNull();
      expect(
        page.shadowRoot?.querySelector('[data-testid="terminal-snapshot-pill"]')
      ).not.toBeNull();
    });

    const banner = page.shadowRoot!.querySelector('[data-testid="terminal-suspended-banner"]');
    expect(banner).not.toBeNull();
    expect(banner?.getAttribute('role')).toBe('region');
    expect(banner?.getAttribute('aria-label')).toBe('Suspended agent status');
    expect(banner?.textContent).toContain('Agent suspended');
    expect(banner?.textContent).toContain('Suspended by the hub because it was idle');

    const pill = page.shadowRoot!.querySelector('[data-testid="terminal-snapshot-pill"]');
    expect(pill?.textContent?.trim()).toMatch(/^Snapshot · /);
    const tooltip = pill?.closest('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toBeTruthy();

    const truncated = page.shadowRoot!.querySelector('[data-testid="terminal-snapshot-truncated"]');
    expect(truncated?.textContent?.trim()).toBe('truncated');

    const screenEl = page.shadowRoot!.querySelector(
      '.error-state scion-agent-suspend-screen[variant="pane"]'
    )!;
    const paneRegion = screenEl.shadowRoot!.querySelector('[data-testid="suspend-screen-pane"]');
    expect(paneRegion?.getAttribute('role')).toBe('region');
    expect(paneRegion?.getAttribute('aria-label')).toBe('Read-only terminal snapshot');
    const viewport = screenEl.shadowRoot!.querySelector('[data-testid="suspend-screen-viewport"]');
    expect(viewport?.getAttribute('aria-hidden')).toBeNull();
    expect(viewport?.hasAttribute('inert')).toBe(false);
    expect(
      screenEl.shadowRoot!.querySelector('[data-testid="suspend-screen-tag"]')?.textContent?.trim()
    ).toBe('Read-only snapshot');
    expect(
      screenEl.shadowRoot!.querySelector('[data-testid="suspend-screen-copy"]')?.textContent?.trim()
    ).toContain('Copy text');

    // Banner actions remain interactive and keep Resume -> Retry focus order.
    const resumeBtn = banner!.querySelector<HTMLElement>('[data-testid="terminal-resume-btn"]');
    const retryBtn = banner!.querySelector<HTMLButtonElement>('.secondary-retry-btn');
    expect(resumeBtn).not.toBeNull();
    expect(retryBtn).not.toBeNull();
    expect(retryBtn?.disabled).toBe(false);
    const actions = Array.from(
      banner!.querySelectorAll(
        '.suspended-banner-actions > sl-button, .suspended-banner-actions > button'
      )
    );
    expect(actions).toEqual([resumeBtn, retryBtn]);
  });

  it('renders same banner over quiet empty canvas with no new error text when capture is missing (404) or fails (500)', async () => {
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
    for (const status of [404, 500] as const) {
      setupSuspendedWithScreen({
        screenResponse: () => json({ error: { code: 'unavailable' } }, status),
      });

      await vi.waitFor(() => {
        expect(
          page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')
        ).not.toBeNull();
      });
      await vi.waitFor(() => {
        expect(fetcher.mock.calls.some(([url]) => requestUrl(url) === screenUrl)).toBe(true);
      });
      await page.updateComplete;

      const banner = page.shadowRoot?.querySelector('[data-testid="terminal-suspended-banner"]');
      expect(banner).not.toBeNull();
      expect(banner?.textContent).toContain('Agent suspended');
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-snapshot-pill"]')).toBeNull();

      const screenEl = page.shadowRoot?.querySelector('scion-agent-suspend-screen');
      expect(
        screenEl?.shadowRoot?.querySelector('[data-testid="suspend-screen-pane"]') ?? null
      ).toBeNull();
      expect(
        screenEl?.shadowRoot?.querySelector('[data-testid="suspend-screen-empty"]') ?? null
      ).toBeNull();
      expect(
        screenEl?.shadowRoot?.querySelector('[data-testid="suspend-screen-empty-canvas"]') ?? null
      ).not.toBeNull();
      const errorText = page.shadowRoot!.querySelector('.error-state')!.textContent!;
      expect(errorText).not.toContain('No screen was saved');
    }
    warnSpy.mockRestore();
  });

  it('renders same banner over quiet empty canvas without fetching /screen when viewer lacks attach permission', async () => {
    setupSuspendedWithScreen({
      agentOverrides: { _capabilities: { actions: ['read', 'lifecycle'] } },
    });

    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('[data-testid="terminal-resume-btn"]')).not.toBeNull();
    });
    await page.updateComplete;

    expect(
      page.shadowRoot?.querySelector('[data-testid="terminal-suspended-banner"]')
    ).not.toBeNull();
    expect(
      page.shadowRoot?.querySelector('[data-testid="suspend-screen-empty-canvas"]')
    ).not.toBeNull();
    expect(page.shadowRoot?.querySelector('scion-agent-suspend-screen')).toBeNull();
    expect(fetcher.mock.calls.some(([url]) => requestUrl(url).endsWith('/screen'))).toBe(false);
  });

  it('transitions banner inline on Resume and keeps snapshot visible until live PTY attaches', async () => {
    setupSuspendedWithScreen();

    await vi.waitFor(() => {
      const screenEl = page.shadowRoot?.querySelector('scion-agent-suspend-screen');
      expect(
        screenEl?.shadowRoot?.querySelector('[data-testid="suspend-screen-pane"]')
      ).not.toBeNull();
      expect(terminal.instances.length).toBeGreaterThanOrEqual(1);
    });

    const snapshotTerm = terminal.instances[0];
    const source = FakeEventSource.instances[0];
    source.onopen?.();
    await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));

    let resolveStart!: (res: Response) => void;
    const pendingStart = new Promise<Response>((resolve) => {
      resolveStart = resolve;
    });
    let isRunning = false;
    fetcher.mockImplementation((url, init) => {
      const href = requestUrl(url);
      if (href.endsWith(`/api/v1/agents/${agentId}/start`) && init?.method === 'POST') {
        return pendingStart;
      }
      if (href.endsWith(`/api/v1/agents/${agentId}`)) {
        return Promise.resolve(
          json({
            id: agentId,
            projectId,
            name: 'test-agent',
            phase: isRunning ? 'running' : 'starting',
            _capabilities: { actions: ['read', 'lifecycle', 'attach'] },
          })
        );
      }
      return Promise.resolve(json({ ok: true }));
    });

    page.shadowRoot!.querySelector<HTMLElement>('[data-testid="terminal-resume-btn"]')!.click();

    // While POST /start is in flight: banner shows "Resuming agent…" and snapshot stays mounted.
    await vi.waitFor(() => {
      const statusText = page.shadowRoot?.querySelector(
        '.error-state [role="status"]'
      )?.textContent;
      expect(statusText).toContain('Resuming agent…');
    });
    expect(
      page.shadowRoot
        ?.querySelector('scion-agent-suspend-screen')
        ?.shadowRoot?.querySelector('[data-testid="suspend-screen-pane"]')
    ).not.toBeNull();
    expect(snapshotTerm.dispose).not.toHaveBeenCalled();

    // After POST /start resolves: banner shows "Starting agent…" and snapshot still stays visible.
    resolveStart(json({ id: agentId, projectId, name: 'test-agent', phase: 'starting' }));
    await vi.waitFor(() => {
      const statusText = page.shadowRoot?.querySelector(
        '.error-state [role="status"]'
      )?.textContent;
      expect(statusText).toContain('Starting agent…');
    });
    expect(
      page.shadowRoot
        ?.querySelector('scion-agent-suspend-screen')
        ?.shadowRoot?.querySelector('[data-testid="suspend-screen-pane"]')
    ).not.toBeNull();
    expect(snapshotTerm.dispose).not.toHaveBeenCalled();

    // Once SSE reports running and live PTY attaches, snapshot clears and disposes cleanly.
    isRunning = true;
    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.status`,
          data: { phase: 'running', activity: 'idle' },
        }),
      })
    );

    await vi.waitFor(() => {
      frames.splice(0).forEach((frame) => frame(0));
      expect(FakeSocket.instances).toHaveLength(1);
    });
    FakeSocket.instances[0].open();
    FakeSocket.instances[0].data();
    await page.updateComplete;

    expect(page.session?.state.connection).toBe('connected');
    expect(page.shadowRoot?.querySelector('scion-agent-suspend-screen')).toBeNull();
    expect(snapshotTerm.dispose).toHaveBeenCalledTimes(1);
  });

  it('removes snapshot pane when SSE transitions the agent out of suspended', async () => {
    setupSuspendedWithScreen();

    await vi.waitFor(() => {
      const screenEl = page.shadowRoot?.querySelector('scion-agent-suspend-screen');
      expect(
        screenEl?.shadowRoot?.querySelector('[data-testid="suspend-screen-pane"]')
      ).not.toBeNull();
    });

    const source = FakeEventSource.instances[0];
    source.onopen?.();
    await vi.waitFor(() => expect(registry.metadata.get(agentId)?.availability).toBe('ready'));

    source.dispatchEvent(
      new MessageEvent('update', {
        data: JSON.stringify({
          subject: `agent.${agentId}.status`,
          data: { phase: 'stopped' },
        }),
      })
    );

    await vi.waitFor(() => {
      expect(page.shadowRoot?.querySelector('scion-agent-suspend-screen')).toBeNull();
    });
  });
});
