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

import { describe, it, expect, afterEach } from 'vitest';
import { render } from 'lit';
import {
  agentBadges,
  agentType,
  type ScionAgentBadges,
  type ScionAgentType,
} from './agent-badges.js';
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

async function mount(
  props: Partial<Pick<ScionAgentBadges, 'vendor' | 'size' | 'harness'>>
): Promise<ScionAgentBadges> {
  const el = document.createElement('scion-agent-badges');
  Object.assign(el, props);
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

const mark = (el: HTMLElement): HTMLImageElement | null =>
  el.shadowRoot!.querySelector<HTMLImageElement>('img.mark');
/** The vendor file a mark shows (its src names the vendor-marks file). */
const markFile = (el: HTMLElement): string =>
  /vendor-marks\/([a-z]+)\.png/.exec(mark(el)?.getAttribute('src') ?? '')?.[1] ?? '';
const chip = (el: HTMLElement): HTMLElement | null =>
  el.shadowRoot!.querySelector<HTMLElement>('.size');
const label = (el: HTMLElement): string =>
  el.shadowRoot!.querySelector('.badges')?.getAttribute('title') ?? '';

describe('scion-agent-badges', () => {
  afterEach(() => {
    document.body.querySelectorAll('scion-agent-badges').forEach((n) => n.remove());
    document.body.querySelectorAll('scion-agent-type').forEach((n) => n.remove());
    document.body.querySelectorAll('div[data-host]').forEach((n) => n.remove());
    applyBranding(null);
  });

  it('renders nothing while the setting is off', async () => {
    setBadges('off');
    const el = await mount({ vendor: 'anthropic', size: 'large' });
    expect(el.shadowRoot!.querySelector('.badges')).toBeNull();
    expect(el.shadowRoot!.textContent?.trim()).toBe('');
  });

  it('renders nothing when branding is unset (default off)', async () => {
    const el = await mount({ vendor: 'anthropic', size: 'large' });
    expect(el.shadowRoot!.querySelector('.badges')).toBeNull();
  });

  it('reacts live across all 4 combinations of harness and model badge toggles', async () => {
    const el = await mount({ vendor: 'anthropic', size: 'large' });
    expect(el.shadowRoot!.querySelector('.badges')).toBeNull();

    // Harness on, model off
    setBadges('on', 'off');
    await el.updateComplete;
    expect(markFile(el)).toBe('anthropic');
    expect(chip(el)).toBeNull();
    expect(label(el)).toBe('Harness vendor: Anthropic');

    // Harness off, model on
    setBadges('off', 'on');
    await el.updateComplete;
    expect(mark(el)).toBeNull();
    expect(chip(el)?.textContent).toBe('L');
    expect(label(el)).toBe('Configured model size: Large');

    // Both on
    setBadges('on', 'on');
    await el.updateComplete;
    expect(markFile(el)).toBe('anthropic');
    expect(chip(el)?.textContent).toBe('L');
    expect(label(el)).toBe('Harness vendor: Anthropic\nConfigured model size: Large');

    // Both off
    setBadges('off', 'off');
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.badges')).toBeNull();
  });

  it('renders nothing when only model badge is on and the agent has no model size chip', async () => {
    setBadges('off', 'on');
    const noSize = await mount({ vendor: 'anthropic', size: '' });
    expect(noSize.shadowRoot!.querySelector('.badges')).toBeNull();

    const multiVendor = await mount({ vendor: 'opencode', size: 'large' });
    expect(chip(multiVendor)?.textContent).toBe('L');
  });

  describe('setting on', () => {
    afterEach(() => applyBranding(null));
    const on = (): void => {
      setBadges('on');
    };

    it('shows the vendor mark image and the size chip, with both in the tooltip', async () => {
      on();
      const el = await mount({ vendor: 'anthropic', size: 'extra-large' });
      expect(markFile(el)).toBe('anthropic');
      expect(mark(el)?.getAttribute('alt')).toBe('Anthropic');
      expect(mark(el)?.getAttribute('width')).toBe('16');
      expect(mark(el)?.getAttribute('height')).toBe('16');
      expect(mark(el)?.getAttribute('referrerpolicy')).toBe('no-referrer');
      expect(chip(el)?.textContent).toBe('XL');
      expect(label(el)).toBe('Harness vendor: Anthropic\nConfigured model size: Extra large');
      // One accessible name: role=img makes the img alt and chip presentational.
      const group = el.shadowRoot!.querySelector('.badges');
      expect(group?.getAttribute('role')).toBe('img');
      expect(group?.getAttribute('aria-label')).toBe(label(el));
    });

    it('omits the size chip when the size is empty', async () => {
      on();
      const el = await mount({ vendor: 'openai', size: '' });
      expect(markFile(el)).toBe('openai');
      expect(chip(el)).toBeNull();
      expect(label(el)).toBe('Harness vendor: OpenAI');
    });

    it('shows both the harness mark and size chip for a multi-vendor harness when size is present', async () => {
      on();
      const el = await mount({ vendor: 'opencode', size: 'large' });
      expect(markFile(el)).toBe('opencode');
      expect(mark(el)?.getAttribute('alt')).toBe('OpenCode');
      expect(chip(el)?.textContent).toBe('L');
      expect(label(el)).toBe('Harness: OpenCode\nConfigured model size: Large');
    });

    it('shows the neutral unknown mark, named by the raw vendor, for a vendor the map lacks', async () => {
      on();
      const unmapped = await mount({ vendor: 'acme', size: 'small' });
      expect(markFile(unmapped)).toBe('unknown');
      expect(mark(unmapped)?.getAttribute('alt')).toBe('acme');
      expect(chip(unmapped)?.textContent).toBe('S');
      expect(label(unmapped)).toBe('Harness vendor: acme\nConfigured model size: Small');
    });

    it('shows the neutral unknown mark for a missing vendor (custom harness)', async () => {
      on();
      const missing = await mount({});
      expect(markFile(missing)).toBe('unknown');
      expect(mark(missing)?.getAttribute('alt')).toBe('Unknown');
      expect(label(missing)).toBe('Harness: unknown');
      expect(chip(missing)).toBeNull();
    });

    it('names the harness in the tooltip when the row carries it', async () => {
      on();
      const el = await mount({ vendor: 'google', size: 'medium', harness: 'gemini-cli' });
      expect(label(el)).toBe('Harness: Gemini CLI (Google)\nConfigured model size: Medium');
    });

    it('agentBadges() binds the row fields, treating absent and cleared values as empty', async () => {
      on();
      const host = document.createElement('div');
      host.dataset.host = '';
      document.body.appendChild(host);
      const row = {
        id: 'a1',
        harnessVendor: 'xai',
        modelSize: '',
        appliedConfig: { harness: 'grok-build' },
      } as unknown as Agent;
      render(agentBadges(row), host);
      const el = host.querySelector('scion-agent-badges')!;
      await el.updateComplete;
      expect(el.vendor).toBe('xai');
      expect(el.size).toBe('');
      expect(el.harness).toBe('grok-build');
      expect(markFile(el)).toBe('xai');
      expect(chip(el)).toBeNull();

      render(agentBadges({ id: 'a2' } as Agent), host);
      await el.updateComplete;
      expect(el.vendor).toBe('');
      expect(el.harness).toBe('');
      expect(markFile(el)).toBe('unknown');
    });

    it('renders custom harness icon strictly via <img> and supports compact rows carrying harness', async () => {
      applyBranding({
        name: 'Scion',
        shortName: 'Scion',
        attribution: 'shown',
        themeColor: '#1e293b',
        agentHarnessBadge: 'on',
        agentModelBadge: 'on',
        harnessIcons: {
          'my-harness': '/brand/harness/my-harness?v=abcd1234',
        },
      });
      const host = document.createElement('div');
      host.dataset.host = '';
      document.body.appendChild(host);
      // Compact row: carries top-level `harness` with no `appliedConfig` and no `harnessVendor`.
      const compactCustom = {
        id: 'a3',
        harness: 'my-harness',
        modelSize: 'small',
      } as unknown as Agent;
      render(agentBadges(compactCustom), host);
      const el = host.querySelector('scion-agent-badges')!;
      await el.updateComplete;

      const img = mark(el);
      expect(img?.tagName.toLowerCase()).toBe('img');
      expect(img?.getAttribute('src')).toBe('/brand/harness/my-harness?v=abcd1234');
      expect(el.shadowRoot!.querySelector('svg')).toBeNull();
      expect(chip(el)?.textContent).toBe('S');
    });
  });
});

async function mountType(
  props: Partial<Pick<ScionAgentType, 'vendor' | 'size' | 'harness' | 'template' | 'fallbackIcon'>>
): Promise<ScionAgentType> {
  const el = document.createElement('scion-agent-type');
  Object.assign(el, props);
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

describe('scion-agent-type', () => {
  afterEach(() => {
    document.body.querySelectorAll('scion-agent-type').forEach((n) => n.remove());
    document.body.querySelectorAll('div[data-host]').forEach((n) => n.remove());
    applyBranding(null);
  });

  it('renders [harness] [template] [model] across all 4 toggle states without stray gaps', async () => {
    const el = await mountType({
      vendor: 'anthropic',
      size: 'auto',
      harness: 'claude',
      template: 'developer',
    });

    // Both off: plain template, no mark, no chip, no fallback icon
    expect(mark(el)).toBeNull();
    expect(el.shadowRoot!.querySelector('sl-icon')).toBeNull();
    expect(el.shadowRoot!.querySelector('.template')?.textContent).toBe('developer');
    expect(chip(el)).toBeNull();

    // Both on: mark + template + chip
    setBadges('on', 'on');
    await el.updateComplete;
    expect(markFile(el)).toBe('anthropic');
    expect(mark(el)?.getAttribute('title')).toBe('Harness: Claude (Anthropic)');
    expect(el.shadowRoot!.querySelector('.template')?.textContent).toBe('developer');
    expect(chip(el)?.textContent).toBe('Auto');
    expect(chip(el)?.getAttribute('title')).toBe('Configured model size: Auto');

    // Harness only: mark + template, no chip element
    setBadges('on', 'off');
    await el.updateComplete;
    expect(markFile(el)).toBe('anthropic');
    expect(el.shadowRoot!.querySelector('.template')?.textContent).toBe('developer');
    expect(chip(el)).toBeNull();

    // Model only: template + chip, no mark element
    setBadges('off', 'on');
    await el.updateComplete;
    expect(mark(el)).toBeNull();
    expect(el.shadowRoot!.querySelector('.template')?.textContent).toBe('developer');
    expect(chip(el)?.textContent).toBe('Auto');
  });

  it('shows code-square fallback icon when fallbackIcon is true and harness badge is off', async () => {
    setBadges('off', 'on');
    const el = await mountType({
      vendor: 'google',
      size: 'large',
      harness: 'gemini-cli',
      template: 'reviewer',
      fallbackIcon: true,
    });
    expect(mark(el)).toBeNull();
    expect(el.shadowRoot!.querySelector('sl-icon[name="code-square"]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('.template')?.textContent).toBe('reviewer');
    expect(chip(el)?.textContent).toBe('L');

    // Turning harness badge on replaces the fallback icon with the harness mark
    setBadges('on', 'on');
    await el.updateComplete;
    expect(markFile(el)).toBe('google');
    expect(el.shadowRoot!.querySelector('sl-icon[name="code-square"]')).toBeNull();
  });

  it('omits the size chip when modelSize is empty (explicit concrete model ID)', async () => {
    setBadges('on', 'on');
    const el = await mountType({
      vendor: 'anthropic',
      size: '',
      harness: 'claude',
      template: 'developer',
    });
    expect(markFile(el)).toBe('anthropic');
    expect(el.shadowRoot!.querySelector('.template')?.textContent).toBe('developer');
    expect(chip(el)).toBeNull();
  });

  it('shows size chip for multi-vendor harnesses when modelSize is present', async () => {
    setBadges('on', 'on');
    const el = await mountType({
      vendor: 'copilot',
      size: 'auto',
      harness: 'copilot',
      template: 'default',
    });
    expect(markFile(el)).toBe('copilot');
    expect(chip(el)?.textContent).toBe('Auto');
  });

  it('agentType() binds agent fields and fallbackIcon option', async () => {
    setBadges('on', 'on');
    const host = document.createElement('div');
    host.dataset.host = '';
    document.body.appendChild(host);
    const row = {
      id: 'a1',
      template: 'backend',
      harnessVendor: 'openai',
      modelSize: 'medium',
      appliedConfig: { harness: 'codex' },
    } as unknown as Agent;
    render(agentType(row, { fallbackIcon: true }), host);
    const el = host.querySelector('scion-agent-type')!;
    await el.updateComplete;
    expect(el.vendor).toBe('openai');
    expect(el.size).toBe('medium');
    expect(el.harness).toBe('codex');
    expect(el.template).toBe('backend');
    expect(el.fallbackIcon).toBe(true);
    expect(markFile(el)).toBe('openai');
    expect(chip(el)?.textContent).toBe('M');
  });
});
