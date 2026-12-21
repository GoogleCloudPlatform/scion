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
 * Composite agent Type on the graph node (ptone/scion#12433): with the
 * Appearance `agent_harness_badge` / `agent_model_badge` settings on, each
 * node keeps its bare `.name` and renders `scion-agent-type` inside `.meta`
 * at the bottom of the card; with both settings off `.meta` renders plain
 * template text with no `scion-agent-type` element.
 */

import { describe, it, expect, beforeAll, afterEach, vi } from 'vitest';
import './agent-tree-view.js';
import type { ScionAgentTreeView } from './agent-tree-view.js';
import { applyBranding } from '../../client/branding.js';
import type { Agent } from '../../shared/types.js';

function setBadges(harness: 'on' | 'off', model: 'on' | 'off' = harness): void {
  applyBranding({
    name: 'Scion',
    shortName: 'Scion',
    attribution: 'shown',
    themeColor: '#1e293b',
    agentHarnessBadge: harness,
    agentModelBadge: model,
  });
}

beforeAll(() => {
  const store = new Map<string, string>();
  vi.stubGlobal('localStorage', {
    getItem: (k: string) => store.get(k) ?? null,
    setItem: (k: string, v: string) => void store.set(k, String(v)),
    removeItem: (k: string) => void store.delete(k),
    clear: () => store.clear(),
  });
});

function agent(id: string, overrides: Partial<Agent> = {}): Agent {
  return {
    id,
    name: id,
    projectId: 'p1',
    template: 't',
    phase: 'running',
    ancestry: ['user-1'],
    ...overrides,
  } as Agent;
}

async function mount(agents: Agent[]): Promise<ScionAgentTreeView> {
  const el = document.createElement('scion-agent-tree-view');
  el.agents = agents;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

function node(el: ScionAgentTreeView, id: string): HTMLElement {
  return el.shadowRoot!.querySelector<HTMLElement>(`a.node[data-agent-id="${id}"]`)!;
}

describe('scion-agent-tree-view agent badges', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    applyBranding(null);
  });

  it('renders composite Type in .meta and keeps .name bare when on', async () => {
    setBadges('on');
    const el = await mount([
      agent('a1', { harnessVendor: 'anthropic', modelSize: 'medium' }),
      agent('a2', { harnessVendor: 'copilot', modelSize: 'auto' }),
    ]);

    const n1 = node(el, 'a1');
    expect(n1.querySelector('.name-row')).toBeNull();
    expect(n1.querySelector(':scope > .name')?.textContent).toBe('a1');
    const typeEl = n1.querySelector('.meta scion-agent-type') as HTMLElement | null;
    expect(typeEl).not.toBeNull();
    expect(typeEl!.getAttribute('vendor')).toBe('anthropic');
    expect(typeEl!.getAttribute('size')).toBe('medium');
    expect(typeEl!.getAttribute('template')).toBe('t');

    const other = node(el, 'a2').querySelector('.meta scion-agent-type');
    expect(other?.getAttribute('vendor')).toBe('copilot');
    expect(other?.getAttribute('size')).toBe('auto');
  });

  it('updates a node in place when a live update changes its fields', async () => {
    setBadges('on');
    const el = await mount([agent('a1', { harnessVendor: 'google', modelSize: 'large' })]);
    const before = node(el, 'a1').querySelector('.meta scion-agent-type');

    el.agents = [agent('a1', { harnessVendor: 'google', modelSize: '' })];
    await el.updateComplete;

    const after = node(el, 'a1').querySelector('.meta scion-agent-type');
    expect(after).toBe(before);
    expect(after?.getAttribute('size')).toBe('');
  });

  it('leaves the node unchanged when off', async () => {
    setBadges('off');
    const el = await mount([agent('a1', { harnessVendor: 'anthropic', modelSize: 'large' })]);

    const n = node(el, 'a1');
    expect(n.querySelector('scion-agent-type')).toBeNull();
    expect(n.querySelector('scion-agent-badges')).toBeNull();
    expect(n.querySelector('.name-row')).toBeNull();
    expect(n.querySelector(':scope > .name')?.textContent).toBe('a1');
    expect(n.querySelector('.meta')?.textContent).toBe('t');
  });

  it('honors harness-only and model-only toggles independently on graph nodes', async () => {
    setBadges('on', 'off');
    const el = await mount([agent('a1', { harnessVendor: 'anthropic', modelSize: 'medium' })]);

    const typeEl = node(el, 'a1').querySelector('.meta scion-agent-type') as
      | (HTMLElement & { updateComplete: Promise<unknown> })
      | null;
    expect(typeEl).not.toBeNull();
    await typeEl!.updateComplete;
    expect(typeEl!.shadowRoot?.querySelector('img.mark')).not.toBeNull();
    expect(typeEl!.shadowRoot?.querySelector('.size')).toBeNull();

    setBadges('off', 'on');
    await el.updateComplete;
    await typeEl!.updateComplete;
    expect(typeEl!.shadowRoot?.querySelector('img.mark')).toBeNull();
    expect(typeEl!.shadowRoot?.querySelector('sl-icon[name="code-square"]')).toBeNull();
    expect(typeEl!.shadowRoot?.querySelector('.size')?.textContent).toBe('M');
  });

  it('places the 32px avatar, slug, and mode icon inline on the first row via CSS grid', async () => {
    const el = await mount([
      agent('a1', {
        name: 'very-long-agent-slug-name-for-truncation-check',
        avatar: { family: 'pocket-bots', version: '1', body: 'pip', palette: 'jade' },
      }),
    ]);

    const n1 = node(el, 'a1');
    const av = n1.querySelector<HTMLElement & { size: number; placement: string }>(
      ':scope > scion-agent-avatar.node-avatar'
    );
    const nameEl = n1.querySelector(':scope > .name');
    const modeIcon = n1.querySelector(':scope > .mode-icon');
    expect(av).not.toBeNull();
    expect(av!.size).toBe(32);
    expect(av!.placement).toBe('graph');
    expect(nameEl?.textContent).toBe('very-long-agent-slug-name-for-truncation-check');
    expect(modeIcon).not.toBeNull();
    expect(av!.compareDocumentPosition(nameEl!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(
      nameEl!.compareDocumentPosition(modeIcon!) & Node.DOCUMENT_POSITION_FOLLOWING
    ).toBeTruthy();

    const styleText =
      (el.constructor as typeof HTMLElement & { styles?: { cssText?: string } }).styles?.cssText ??
      '';
    expect(styleText).toContain('display: grid');
    expect(styleText).toContain('grid-template-columns: auto minmax(0, 1fr) auto');
    expect(styleText).not.toContain('padding: 32px 10px 12px 10px');
  });
});
