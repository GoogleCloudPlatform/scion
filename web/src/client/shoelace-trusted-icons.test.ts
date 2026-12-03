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
 * Trusted Types boundary tests for Shoelace `<sl-icon>` (ptone/scion#6367).
 *
 * Installs a stand-in `trustedTypes` before Shoelace or Lit load and wraps
 * markup-parsing sinks (`innerHTML`, `DOMParser.parseFromString`, etc.) so any
 * plain-string assignment is recorded as `policy: null`.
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
      const set = desc.set;
      Object.defineProperty(p, name, {
        ...desc,
        set(this: unknown, value: unknown) {
          set.call(this, record(sink, value));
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

// Imported after the Trusted Types stand-in and sink wrappers are installed.
const { setBasePath } = await import('@shoelace-style/shoelace/dist/utilities/base-path.js');
setBasePath('/shoelace');
await import('@shoelace-style/shoelace/dist/components/icon/icon.js');
const { registerIconLibrary, unregisterIconLibrary } =
  await import('@shoelace-style/shoelace/dist/components/icon/library.js');
const {
  installTrustedShoelaceIcons,
  clearTrustedShoelaceIconCacheForTest,
  sanitizeSvgElementForTest,
} = await import('./shoelace-trusted-icons.js');
installTrustedShoelaceIcons();

const SAMPLE_SVG =
  '<svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 16 16"><path d="M1 1h14v14H1z"/></svg>';

function flagged(): SinkCall[] {
  return sinkState.calls.filter((c) => c.policy === null);
}

describe('Shoelace <sl-icon> Trusted Types boundary', () => {
  beforeEach(() => {
    document.body.replaceChildren();
    clearTrustedShoelaceIconCacheForTest();
    sinkState.calls.length = 0;
  });

  afterEach(() => {
    document.body.replaceChildren();
    unregisterIconLibrary('test-custom');
    vi.unstubAllGlobals();
  });

  it('loads default library icons through the named policy with zero plain-string sinks', async () => {
    const fetchMock = vi.fn(() => Promise.resolve(new Response(SAMPLE_SVG, { status: 200 })));
    vi.stubGlobal('fetch', fetchMock);

    const icon = document.createElement('sl-icon') as HTMLElement & { name: string };
    icon.name = 'cpu';
    let loaded = false;
    icon.addEventListener('sl-load', () => {
      loaded = true;
    });
    document.body.appendChild(icon);

    await vi.waitFor(() => {
      expect(loaded).toBe(true);
    });

    const svg = icon.shadowRoot?.querySelector('svg[part~="svg"]');
    expect(svg).not.toBeNull();
    expect(svg?.querySelector('path')?.getAttribute('d')).toBe('M1 1h14v14H1z');
    expect(flagged()).toEqual([]);
    expect(sinkState.policies).toContain('scion-shoelace-icon');
    expect(sinkState.policies).not.toContain('default');
    expect(sinkState.calls).toEqual([
      { sink: 'DOMParser.parseFromString', policy: 'scion-shoelace-icon' },
    ]);
  });

  it('loads Shoelace system library icons (without xmlns) in the SVG namespace with zero plain-string sinks', async () => {
    const fetchMock = vi.fn((url: string | URL | Request) => {
      const urlStr = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      const comma = urlStr.indexOf(',');
      const decoded = comma >= 0 ? decodeURIComponent(urlStr.slice(comma + 1)) : '';
      return Promise.resolve(new Response(decoded, { status: 200 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const icon = document.createElement('sl-icon') as HTMLElement & {
      library: string;
      name: string;
    };
    icon.library = 'system';
    icon.name = 'check';
    let loaded = false;
    icon.addEventListener('sl-load', () => {
      loaded = true;
    });
    document.body.appendChild(icon);

    await vi.waitFor(() => {
      expect(loaded).toBe(true);
    });

    const svg = icon.shadowRoot?.querySelector('svg[part~="svg"]');
    expect(svg).not.toBeNull();
    expect(svg?.namespaceURI).toBe('http://www.w3.org/2000/svg');
    expect(flagged()).toEqual([]);
  });

  it('strips active elements and dangerous attributes from parsed SVGs', async () => {
    // Note: happy-dom's DOMParser drops `<script>` inside `<svg>` (along with
    // every sibling after it) and does not keep `<style>` inside `<svg>`, so
    // `<script>` and `<style>` are tested directly via `sanitizeSvgElementForTest`
    // below rather than mixed into this fixture.
    const maliciousSvg =
      '<svg viewBox="0 0 16 16" onload="window.__pwned=1" style="color:red">' +
      '<path d="M1 1" onclick="window.__pwned=1" xlink:href="javascript:alert(1)"></path>' +
      '<foreignObject><img src="x" onerror="window.__pwned=1"></foreignObject>' +
      '<a href="javascript:alert(1)"><circle cx="8" cy="8" r="4"></circle></a>' +
      '<use href="#external"></use>' +
      '<animate attributeName="x" from="0" to="1"></animate>' +
      '<set attributeName="x" to="1"></set>' +
      '</svg>';

    // Precondition: prove the test parser actually retains the disallowed
    // elements before sanitization so this test cannot silently go vacuous.
    const rawDoc = new DOMParser().parseFromString(maliciousSvg, 'text/html');
    const preSvg = rawDoc.body.firstElementChild;
    expect(preSvg?.tagName.toLowerCase()).toBe('svg');
    for (const selector of ['foreignObject', 'img', 'a', 'use', 'animate', 'set']) {
      expect(preSvg?.querySelector(selector), `precondition: ${selector}`).not.toBeNull();
    }
    // Clear the sink call recorded by the precondition DOMParser probe above.
    sinkState.calls.length = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(new Response(maliciousSvg, { status: 200 })))
    );

    const icon = document.createElement('sl-icon') as HTMLElement & { name: string };
    icon.name = 'evil-test';
    let loaded = false;
    icon.addEventListener('sl-load', () => {
      loaded = true;
    });
    document.body.appendChild(icon);

    await vi.waitFor(() => {
      expect(loaded).toBe(true);
    });

    const svg = icon.shadowRoot?.querySelector('svg');
    expect(svg).not.toBeNull();
    expect(svg?.hasAttribute('onload')).toBe(false);
    expect(svg?.hasAttribute('style')).toBe(false);
    expect(svg?.querySelector('foreignObject, img, a, use, animate, set')).toBeNull();
    const path = svg?.querySelector('path');
    expect(path).not.toBeNull();
    expect(path?.hasAttribute('onclick')).toBe(false);
    expect(path?.hasAttribute('xlink:href')).toBe(false);
    expect((window as unknown as { __pwned?: number }).__pwned).toBeUndefined();
    expect(flagged()).toEqual([]);
  });

  it('removes non-allowlisted elements including script when sanitizing a DOM tree directly', () => {
    const svgNS = 'http://www.w3.org/2000/svg';
    const svg = document.createElementNS(svgNS, 'svg');
    const path = document.createElementNS(svgNS, 'path');
    path.setAttribute('d', 'M1 1');
    const script = document.createElementNS(svgNS, 'script');
    script.textContent = 'window.__pwned = 1';
    const foreignObject = document.createElementNS(svgNS, 'foreignObject');
    const img = document.createElement('img');
    img.setAttribute('src', 'x');
    img.setAttribute('onerror', 'window.__pwned = 1');
    foreignObject.appendChild(img);
    const anchor = document.createElementNS(svgNS, 'a');
    anchor.setAttribute('href', 'javascript:alert(1)');
    const use = document.createElementNS(svgNS, 'use');
    use.setAttribute('href', '#external');
    const style = document.createElementNS(svgNS, 'style');
    style.textContent = 'path { fill: red; }';
    svg.append(path, script, foreignObject, anchor, use, style);

    for (const selector of ['script', 'foreignObject', 'img', 'a', 'use', 'style']) {
      expect(svg.querySelector(selector), `precondition: ${selector}`).not.toBeNull();
    }

    sanitizeSvgElementForTest(svg);

    expect(svg.querySelector('script, foreignObject, img, a, use, style')).toBeNull();
    expect(svg.querySelector('path')?.getAttribute('d')).toBe('M1 1');
  });

  it('caches parsed SVGs across icons and runs custom library mutators', async () => {
    const fetchMock = vi.fn(() => Promise.resolve(new Response(SAMPLE_SVG, { status: 200 })));
    vi.stubGlobal('fetch', fetchMock);
    const mutator = vi.fn((svg: SVGElement) => {
      svg.setAttribute('data-mutated', 'yes');
    });
    registerIconLibrary('test-custom', {
      resolver: (name) => `/custom/${name}.svg`,
      mutator,
    });

    const a = document.createElement('sl-icon') as HTMLElement & { library: string; name: string };
    a.library = 'test-custom';
    a.name = 'same';
    const b = document.createElement('sl-icon') as HTMLElement & { library: string; name: string };
    b.library = 'test-custom';
    b.name = 'same';
    let loads = 0;
    a.addEventListener('sl-load', () => loads++);
    b.addEventListener('sl-load', () => loads++);
    document.body.append(a, b);

    await vi.waitFor(() => {
      expect(loads).toBe(2);
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(mutator).toHaveBeenCalledTimes(2);
    expect(a.shadowRoot?.querySelector('svg')?.getAttribute('data-mutated')).toBe('yes');
    expect(b.shadowRoot?.querySelector('svg')?.getAttribute('data-mutated')).toBe('yes');
    expect(flagged()).toEqual([]);
  });

  it('evicts retryable HTTP 500 errors from cache while emitting sl-error', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response('err', { status: 500 }))
      .mockResolvedValueOnce(new Response(SAMPLE_SVG, { status: 200 }));
    vi.stubGlobal('fetch', fetchMock);

    const first = document.createElement('sl-icon') as HTMLElement & { name: string };
    first.name = 'flaky';
    let errored = false;
    first.addEventListener('sl-error', () => {
      errored = true;
    });
    document.body.appendChild(first);
    await vi.waitFor(() => {
      expect(errored).toBe(true);
    });

    const second = document.createElement('sl-icon') as HTMLElement & { name: string };
    second.name = 'flaky';
    let loaded = false;
    second.addEventListener('sl-load', () => {
      loaded = true;
    });
    document.body.appendChild(second);
    await vi.waitFor(() => {
      expect(loaded).toBe(true);
    });

    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(flagged()).toEqual([]);
  });
});
