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
import '@shoelace-style/shoelace/dist/components/tooltip/tooltip.js';
import './chat-header-status-badge.js';
import {
  resolveIconOnlyGlyph,
  type ScionChatHeaderStatusBadge,
} from './chat-header-status-badge.js';
import type { StatusType } from '../status-badge.js';
import { ACTIVITY_DISPLAY, PHASE_DISPLAY } from '../../../shared/agent-state-display-core.js';

describe('scion-chat-header-status-badge', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  async function mount(props: {
    status: StatusType;
    label?: string;
    tooltip?: string;
  }): Promise<ScionChatHeaderStatusBadge> {
    const el = document.createElement('scion-chat-header-status-badge');
    el.status = props.status;
    if (props.label !== undefined) el.label = props.label;
    if (props.tooltip !== undefined) el.tooltip = props.tooltip;
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  it('renders icon-only pill without visible words while preserving aria-label, role, tabindex, tooltip, and pulse rules', async () => {
    const tipText = 'Suspended by the hub because it was idle.';
    const el = await mount({
      status: 'suspended',
      label: 'suspended · idle (idle)',
      tooltip: tipText,
    });

    const badge = el.shadowRoot?.querySelector('.badge');
    expect(badge?.classList.contains('icon-only')).toBe(true);
    expect(badge?.classList.contains('warning')).toBe(true);
    expect(badge?.classList.contains('pulse')).toBe(false);
    expect(badge?.getAttribute('role')).toBe('img');
    expect(badge?.getAttribute('tabindex')).toBe('0');
    expect(badge?.getAttribute('aria-label')).toBe(`suspended · idle (idle): ${tipText}`);
    expect(badge?.textContent?.trim()).toBe('⏸️');
    expect(badge?.querySelector('.emoji')?.getAttribute('aria-hidden')).toBe('true');

    // Lazy tooltip mounts on pointerenter with full state text + hint.
    expect(el.shadowRoot?.querySelector('sl-tooltip')).toBeNull();
    badge?.dispatchEvent(new Event('pointerenter', { bubbles: true }));
    await el.updateComplete;
    const tip = el.shadowRoot?.querySelector('sl-tooltip') as
      | (HTMLElement & { content: string; hoist: boolean; updateComplete: Promise<unknown> })
      | null;
    expect(tip).not.toBeNull();
    expect(tip?.hasAttribute('hoist')).toBe(true);
    expect(tip?.content).toBe(`suspended · idle (idle): ${tipText}`);

    // State without extended tooltip still exposes display label via aria-label and tooltip.
    document.body.innerHTML = '';
    const working = await mount({ status: 'working' });
    const workingBadge = working.shadowRoot?.querySelector('.badge');
    expect(workingBadge?.getAttribute('role')).toBe('img');
    expect(workingBadge?.getAttribute('tabindex')).toBe('0');
    expect(workingBadge?.getAttribute('aria-label')).toBe('working');
    expect(workingBadge?.classList.contains('pulse')).toBe(false);
    expect(workingBadge?.textContent?.trim()).toBe('🔄');

    workingBadge?.dispatchEvent(new FocusEvent('focusin', { bubbles: true }));
    await working.updateComplete;
    const workingTip = working.shadowRoot?.querySelector('sl-tooltip') as
      | (HTMLElement & { content: string })
      | null;
    expect(workingTip?.content).toBe('working');

    // Pulsing state (thinking) gets .pulse while working does not.
    document.body.innerHTML = '';
    const thinking = await mount({ status: 'thinking' });
    expect(thinking.shadowRoot?.querySelector('.badge')?.classList.contains('pulse')).toBe(true);
  });

  it('gives every agent phase and activity state a distinct glyph (zero collisions across all 23 states)', async () => {
    const allStates = [
      ...(Object.keys(PHASE_DISPLAY) as StatusType[]),
      ...(Object.keys(ACTIVITY_DISPLAY) as StatusType[]),
    ];
    expect(allStates.length).toBe(23);

    const seen = new Map<string, StatusType>();
    for (const st of allStates) {
      const glyph = resolveIconOnlyGlyph(st);
      expect(glyph, `empty glyph for ${st}`).toBeTruthy();
      expect(
        seen.has(glyph),
        `icon-only glyph collision: "${glyph}" shared by ${seen.get(glyph)} and ${st}`
      ).toBe(false);
      seen.set(glyph, st);

      const el = await mount({ status: st });
      expect(el.shadowRoot?.querySelector('.badge')?.textContent?.trim()).toBe(glyph);
      document.body.innerHTML = '';
    }
  });

  it('defines 24px pill, 44px touch target via ::before, focus-visible ring, and prefers-reduced-motion in styles', () => {
    const ctor = customElements.get('scion-chat-header-status-badge') as unknown as {
      styles: { cssText: string };
    };
    const cssText = ctor.styles.cssText;
    expect(cssText).toContain('width: 24px');
    expect(cssText).toContain('height: 24px');
    expect(cssText).toContain('inset: -10px');
    expect(cssText).toContain('.badge:focus-visible');
    expect(cssText).toContain('prefers-reduced-motion: reduce');
  });
});
