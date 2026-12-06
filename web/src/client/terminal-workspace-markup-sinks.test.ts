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
 * Verifies that mounting and rendering `TerminalWorkspaceRoot` (including its
 * bulk-action toolbar and per-row rail icon buttons) makes zero plain-string
 * markup-parsing calls (ptone/scion#6367).
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';

interface SinkCall {
  sink: string;
  policy: string | null;
}

const sinkState = vi.hoisted(() => {
  class FakeTrustedHTML {
    constructor(
      readonly value: string,
      readonly policy: string
    ) {}
    toString(): string {
      return this.value;
    }
  }
  interface PolicyRules {
    createHTML?: (s: string) => string;
    createScriptURL?: (s: string) => string;
  }
  interface FakePolicy {
    createHTML: (s: string) => FakeTrustedHTML;
    createScriptURL: (s: string) => string;
  }
  const policies: string[] = [];
  (globalThis as unknown as { trustedTypes: unknown }).trustedTypes = {
    createPolicy(name: string, rules: PolicyRules): FakePolicy {
      policies.push(name);
      return {
        createHTML: (s: string): FakeTrustedHTML =>
          new FakeTrustedHTML(rules.createHTML?.(s) ?? s, name),
        createScriptURL: (s: string): string => rules.createScriptURL?.(s) ?? s,
      };
    },
    getAttributeType: (): null => null,
  };
  return { FakeTrustedHTML, policies, calls: [] as SinkCall[] };
});

function record(sink: string, value: unknown): string {
  const trusted = value instanceof sinkState.FakeTrustedHTML;
  sinkState.calls.push({ sink, policy: trusted ? value.policy : null });
  return String(value);
}

const wrapped = new Set<string>();
const owners = new Map<object, number>();
function ownerKey(owner: object, name: string): string {
  if (!owners.has(owner)) owners.set(owner, owners.size);
  return `${owners.get(owner)}:${name}`;
}

function wrapSetter(proto: object | undefined, name: string, sink: string): void {
  for (let p: object | null = proto ?? null; p; p = Object.getPrototypeOf(p) as object | null) {
    const desc = Object.getOwnPropertyDescriptor(p, name);
    if (desc?.set) {
      const key = ownerKey(p, name);
      if (wrapped.has(key)) return;
      wrapped.add(key);
      const origSet = Reflect.get(desc, 'set') as (this: unknown, value: unknown) => void;
      Object.defineProperty(p, name, {
        ...desc,
        set(this: unknown, value: unknown) {
          origSet.call(this, record(sink, value));
        },
      });
      return;
    }
  }
}

function wrapMethod(proto: object | undefined, name: string, sink: string, argIndex = 0): void {
  for (let p: object | null = proto ?? null; p; p = Object.getPrototypeOf(p) as object | null) {
    const desc = Object.getOwnPropertyDescriptor(p, name);
    if (typeof desc?.value === 'function') {
      const key = ownerKey(p, name);
      if (wrapped.has(key)) return;
      wrapped.add(key);
      const fn = desc.value as (...args: unknown[]) => unknown;
      Object.defineProperty(p, name, {
        ...desc,
        value(this: unknown, ...args: unknown[]) {
          args[argIndex] = record(sink, args[argIndex]);
          return fn.apply(this, args);
        },
      });
      return;
    }
  }
}

wrapSetter(HTMLTemplateElement.prototype, 'innerHTML', 'Element.innerHTML');
wrapSetter(HTMLElement.prototype, 'innerHTML', 'Element.innerHTML');
wrapSetter(HTMLElement.prototype, 'outerHTML', 'Element.outerHTML');
wrapSetter(ShadowRoot.prototype, 'innerHTML', 'ShadowRoot.innerHTML');
wrapMethod(HTMLElement.prototype, 'insertAdjacentHTML', 'Element.insertAdjacentHTML', 1);
wrapMethod(DOMParser.prototype, 'parseFromString', 'DOMParser.parseFromString');
wrapMethod(Range.prototype, 'createContextualFragment', 'Range.createContextualFragment');

vi.mock('@xterm/xterm', () => ({
  Terminal: class {
    cols = 80;
    rows = 24;
    dispose = vi.fn();
    reset = vi.fn();
    write = vi.fn();
    textarea: HTMLTextAreaElement | null = null;
    focus = vi.fn();
    blur = vi.fn();
    refresh = vi.fn();
    parser = { registerOscHandler: vi.fn() };
    loadAddon = vi.fn();
    open = vi.fn();
    onData = vi.fn();
    onBinary = vi.fn();
    onWriteParsed = vi.fn(() => ({ dispose: vi.fn() }));
    attachCustomKeyEventHandler = vi.fn();
  },
}));
vi.mock('@xterm/addon-fit', () => ({
  FitAddon: class {
    fit = vi.fn();
  },
}));
vi.mock('@xterm/addon-web-links', () => ({ WebLinksAddon: class {} }));
vi.mock('@xterm/xterm/css/xterm.css?inline', () => ({ default: '' }));

await import('../components/terminal/terminal-pane.js');
const { TerminalWorkspaceRoot } = await import('./terminal-workspace-root.js');
const { TerminalSessionRegistry } = await import('./terminal-sessions.js');

function flagged(): SinkCall[] {
  return sinkState.calls.filter((c) => c.policy === null);
}

describe('TerminalWorkspaceRoot Trusted Types boundary', () => {
  let root: InstanceType<typeof TerminalWorkspaceRoot>;
  let registry: InstanceType<typeof TerminalSessionRegistry>;

  beforeEach(() => {
    document.body.replaceChildren();
    sinkState.calls.length = 0;
    vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => {
      cb(0);
      return 0;
    });
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(new Response('{}', { status: 200 })))
    );
    vi.stubGlobal(
      'WebSocket',
      class {
        onopen = null;
        onclose = null;
        send = vi.fn();
        close = vi.fn();
        readyState = 0;
      }
    );
    vi.stubGlobal(
      'EventSource',
      class extends EventTarget {
        onopen = null;
        close = vi.fn();
      }
    );
    registry = new TerminalSessionRegistry({
      hubUrl: window.location.origin,
      accountId: 'tt-check',
    });
    root = new TerminalWorkspaceRoot();
  });

  afterEach(() => {
    root.dispose();
    root.element.remove();
    document.body.replaceChildren();
    vi.unstubAllGlobals();
  });

  it('builds bulk actions and rail item icon buttons without plain-string markup parsing', async () => {
    document.body.append(root.element);
    root.create(registry, '11111111-1111-4111-8111-111111111111', { deferConnect: true });
    await Promise.resolve();
    await Promise.resolve();

    // Verify all 5 icon buttons rendered their <sl-icon> children via DOM APIs.
    const bulkReconnectIcon = root.element.querySelector('.terminal-bulk-reconnect sl-icon');
    const bulkRemoveIcon = root.element.querySelector('.terminal-bulk-remove sl-icon');
    expect(bulkReconnectIcon?.getAttribute('name')).toBe('arrow-repeat');
    expect(bulkRemoveIcon?.getAttribute('name')).toBe('trash');

    const railIcons = Array.from(
      root.element.querySelectorAll('.terminal-rail-actions sl-icon')
    ).map((el) => el.getAttribute('name'));
    expect(railIcons).toEqual(['grid', 'arrow-clockwise', 'x-circle']);

    // Zero plain-string markup sinks occurred anywhere during workspace mount/render.
    expect(flagged()).toEqual([]);
    expect(sinkState.policies).not.toContain('default');
  });
});
