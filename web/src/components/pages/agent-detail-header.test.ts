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
 * Header action order on the agent detail page (#2538): the graph link is
 * the leftmost action in every phase, so it never sits between the
 * destructive Stop and Delete buttons. The other actions keep their order.
 */

import { describe, it, expect, beforeAll, afterEach, vi } from 'vitest';
import { render, type TemplateResult } from 'lit';

import type { Agent } from '../../shared/types.js';
import { applyBranding } from '../../client/branding.js';
import { PROVISIONED_ONLY_LABEL } from '../../shared/agent-state-display.js';
import type { ScionPageAgentDetail } from './agent-detail.js';

// chat-thread (imported by agent-detail) pulls in the app entry point,
// which bootstraps the SPA on load; stub it as the chat tests do.
// Remove once chat-thread stops importing client/main (chat lane, ptone/scion#3118).
vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));

const GRAPH = 'graph';

function makeAgent(overrides: Partial<Agent>): Agent {
  return {
    id: 'a-1',
    name: 'agent-1',
    projectId: 'p-1',
    template: 't',
    phase: 'running',
    created: '2026-01-01T00:00:00Z',
    updated: '2026-01-01T00:00:00Z',
    messageMode: 'project',
    _capabilities: { actions: ['read', 'lifecycle', 'attach', 'delete'] },
    ...overrides,
  } as Agent;
}

/** Render the page header for `agent` and return its .header-actions. */
function renderHeaderActions(agent: Agent): Element {
  const el = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
  el.agentId = agent.id;
  (el as unknown as { agent: Agent }).agent = agent;
  const tpl = (el as unknown as { renderHeader(): TemplateResult }).renderHeader();
  const host = document.createElement('div');
  render(tpl, host);
  const actions = host.querySelector('.header-actions');
  expect(actions).not.toBeNull();
  return actions!;
}

/** Label each top-level action in .header-actions, in DOM order. */
function headerActionLabels(agent: Agent): string[] {
  return Array.from(renderHeaderActions(agent).children).map((child) => {
    const link = child.matches('a') ? child : child.querySelector(':scope > a');
    if (link?.getAttribute('href')?.startsWith('/agents/graph?')) return GRAPH;
    const button = child.matches('sl-button') ? child : child.querySelector('sl-button');
    const icon = button?.querySelector('sl-icon')?.getAttribute('name') ?? '';
    const text = button?.textContent?.trim() ?? '';
    return text || icon;
  });
}

describe('agent detail header actions order', () => {
  // The page module graph is large; give the first import headroom.
  beforeAll(async () => {
    await import('./agent-detail.js');
  }, 30_000);

  it('puts the graph link first for a running agent', () => {
    expect(headerActionLabels(makeAgent({ phase: 'running' }))).toEqual([
      GRAPH,
      'Message',
      'Terminal',
      'Suspend',
      'Stop',
      'trash',
    ]);
  });

  it('puts the graph link first for a suspended agent', () => {
    expect(headerActionLabels(makeAgent({ phase: 'suspended' }))).toEqual([
      GRAPH,
      'Message',
      'Terminal',
      'Resume',
      'trash',
    ]);
  });

  it('puts the graph link first for a stopped agent', () => {
    expect(headerActionLabels(makeAgent({ phase: 'stopped' }))).toEqual([
      GRAPH,
      'Message',
      'Terminal',
      'Start',
      'trash',
    ]);
  });

  it('puts the graph link first for an errored agent', () => {
    expect(headerActionLabels(makeAgent({ phase: 'error' }))).toEqual([
      GRAPH,
      'Message',
      'Terminal',
      'Resume (best effort)',
      'Start',
      'trash',
    ]);
  });

  it('puts the graph link first for a created agent', () => {
    expect(headerActionLabels(makeAgent({ phase: 'created' }))).toEqual([
      GRAPH,
      'Message',
      'Terminal',
      'Start',
      'trash',
    ]);
  });

  it('keeps the graph link target and tooltip', () => {
    const first = renderHeaderActions(makeAgent({ phase: 'running' })).firstElementChild!;
    expect(first.tagName.toLowerCase()).toBe('sl-tooltip');
    expect(first.getAttribute('content')).toBe('See this agent in graph');
    expect(first.querySelector('a')!.getAttribute('href')).toBe(
      '/agents/graph?project=p-1&focus=a-1'
    );
  });

  it('URL-encodes the project and agent IDs in the graph link', () => {
    const agent = makeAgent({ id: 'a 1&x', projectId: 'p/1?y' });
    const first = renderHeaderActions(agent).firstElementChild!;
    expect(first.querySelector('a')!.getAttribute('href')).toBe(
      '/agents/graph?project=p%2F1%3Fy&focus=a%201%26x'
    );
  });

  it('puts the graph link before a disabled Message in its own tooltip', () => {
    const agent = makeAgent({
      phase: 'running',
      _messageability: { canMessage: false, canReachViewer: true, reason: 'missing_permission' },
    });
    expect(headerActionLabels(agent)).toEqual([
      GRAPH,
      'Message',
      'Terminal',
      'Suspend',
      'Stop',
      'trash',
    ]);
    const message = renderHeaderActions(agent).children[1];
    expect(message.tagName.toLowerCase()).toBe('sl-tooltip');
    expect(message.getAttribute('content')).toBeTruthy();
    expect(message.querySelector(':scope > sl-button')!.hasAttribute('disabled')).toBe(true);
  });

  // The Edit page (ptone/scion#3975) replaced the Configure page: Edit shows
  // in every phase for a caller who may update the agent, in Configure's
  // place before Delete, whatever the web.agent_edit experiment (which
  // gates only the Edit page's by-tier view).
  describe('Edit button', () => {
    afterEach(() => {
      window.__SCION_FEATURES__ = {};
    });

    it('shows Edit for a running agent with update capability, before Delete', () => {
      window.__SCION_FEATURES__ = { 'web.agent_edit': true };
      expect(
        headerActionLabels(
          makeAgent({
            phase: 'running',
            _capabilities: { actions: ['read', 'lifecycle', 'attach', 'update', 'delete'] },
          })
        )
      ).toEqual([GRAPH, 'Message', 'Terminal', 'Suspend', 'Stop', 'Edit', 'trash']);
    });

    it.each(['created', 'stopped', 'suspended', 'error', 'running'] as const)(
      'shows Edit linking to the Edit page for a %s agent with update capability',
      (phase) => {
        window.__SCION_FEATURES__ = { 'web.agent_edit': true };
        const agent = makeAgent({
          phase,
          _capabilities: { actions: ['read', 'lifecycle', 'update'] },
        });
        expect(headerActionLabels(agent)).toContain('Edit');
        expect(
          renderHeaderActions(agent).querySelector('a[href="/agents/a-1/edit"]')
        ).not.toBeNull();
      }
    );

    it('never shows Configure, nor links to the retired configure page', () => {
      window.__SCION_FEATURES__ = { 'web.agent_edit': true };
      const agent = makeAgent({ phase: 'created', _capabilities: { actions: ['read', 'update'] } });
      expect(headerActionLabels(agent)).not.toContain('Configure');
      expect(renderHeaderActions(agent).querySelector('a[href$="/configure"]')).toBeNull();
    });

    it('shows Edit while the experiment is off too', () => {
      window.__SCION_FEATURES__ = { 'web.agent_edit': false };
      const agent = makeAgent({ phase: 'stopped', _capabilities: { actions: ['read', 'update'] } });
      expect(headerActionLabels(agent)).toContain('Edit');
      expect(renderHeaderActions(agent).querySelector('a[href="/agents/a-1/edit"]')).not.toBeNull();
    });

    it('hides Edit without update capability, a created agent included', () => {
      window.__SCION_FEATURES__ = { 'web.agent_edit': true };
      expect(headerActionLabels(makeAgent({ phase: 'stopped' }))).not.toContain('Edit');
      expect(headerActionLabels(makeAgent({ phase: 'created' }))).not.toContain('Edit');
    });
  });

  it('puts the graph link first even with no other actions permitted', () => {
    expect(
      headerActionLabels(makeAgent({ phase: 'running', _capabilities: { actions: ['read'] } }))
    ).toEqual([GRAPH]);
  });
});

/**
 * Status badges on the agent detail page (ptone/scion#2929): the header
 * and the Phase badge show a provision-only agent as created (not
 * started), and the Phase badge keeps the phase for a running agent.
 */
describe('agent detail status badges', () => {
  beforeAll(async () => {
    await import('./agent-detail.js');
  }, 30_000);

  function makePage(agent: Agent): ScionPageAgentDetail {
    const el = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    el.agentId = agent.id;
    (el as unknown as { agent: Agent }).agent = agent;
    return el;
  }

  function renderTo(tpl: TemplateResult): HTMLElement {
    const host = document.createElement('div');
    render(tpl, host);
    return host;
  }

  /** The status badge in the page header title. */
  function headerBadge(agent: Agent): Element {
    const page = makePage(agent);
    const tpl = (page as unknown as { renderHeader(): TemplateResult }).renderHeader();
    const badge = renderTo(tpl).querySelector(
      'scion-detail-header > scion-status-badge:not([slot])'
    );
    expect(badge).not.toBeNull();
    return badge!;
  }

  /** The status badge in the Phase item of the Current State card. */
  function phaseBadge(agent: Agent): Element {
    const page = makePage(agent);
    const tpl = (
      page as unknown as { renderCurrentStateCard(a: Agent): TemplateResult }
    ).renderCurrentStateCard(agent);
    const item = Array.from(renderTo(tpl).querySelectorAll('.info-item')).find(
      (i) => i.querySelector('.info-label')?.textContent?.trim() === 'Phase'
    );
    const badge = item?.querySelector('scion-status-badge');
    expect(badge).toBeTruthy();
    return badge!;
  }

  const provisionOnly = () => makeAgent({ phase: 'created', provisionedOnly: true });

  it('header: a provision-only agent shows the override label and start hint', () => {
    const badge = headerBadge(provisionOnly());
    expect(badge.getAttribute('label')).toBe(PROVISIONED_ONLY_LABEL);
    expect(badge.getAttribute('tooltip')).toContain('scion start agent-1');
  });

  it('Phase badge: a provision-only agent shows the override label and start hint', () => {
    const badge = phaseBadge(provisionOnly());
    expect(badge.getAttribute('label')).toBe(PROVISIONED_ONLY_LABEL);
    expect(badge.getAttribute('tooltip')).toContain('scion start agent-1');
  });

  it('Phase badge: a running agent keeps its phase, not its activity', () => {
    const badge = phaseBadge(makeAgent({ phase: 'running', activity: 'thinking' }));
    expect(badge.getAttribute('status')).toBe('running');
    expect(badge.getAttribute('label')).toBe('running');
    expect(badge.hasAttribute('tooltip')).toBe(false);
  });

  it('Activity badge: shows tooltip explanation and agent-reported status', () => {
    const agent = makeAgent({
      phase: 'running',
      activity: 'blocked',
      message: 'waiting for review from X',
    });
    const page = makePage(agent);
    const tpl = (
      page as unknown as { renderCurrentStateCard(a: Agent): TemplateResult }
    ).renderCurrentStateCard(agent);
    const item = Array.from(renderTo(tpl).querySelectorAll('.info-item')).find(
      (i) => i.querySelector('.info-label')?.textContent?.trim() === 'Activity'
    );
    const badge = item?.querySelector('scion-status-badge');
    expect(badge?.getAttribute('status')).toBe('blocked');
    expect(badge?.getAttribute('label')).toBe('waiting on others');
    expect(badge?.getAttribute('tooltip')).toContain('expecting to hear back');
    expect(badge?.getAttribute('tooltip')).toContain('Agent says: waiting for review from X');
  });
});

describe('agent detail header labels', () => {
  beforeAll(async () => {
    await import('./agent-detail.js');
  }, 30_000);

  function renderHeaderHost(agent: Agent): HTMLElement {
    const el = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    el.agentId = agent.id;
    (el as unknown as { agent: Agent }).agent = agent;
    const tpl = (el as unknown as { renderHeader(): TemplateResult }).renderHeader();
    const host = document.createElement('div');
    render(tpl, host);
    return host;
  }

  it('omits header labels when the agent has no labels', () => {
    const host = renderHeaderHost(makeAgent({ labels: undefined }));
    expect(host.querySelector('[data-testid="agent-header-labels"]')).toBeNull();

    const emptyHost = renderHeaderHost(makeAgent({ labels: {} }));
    expect(emptyHost.querySelector('[data-testid="agent-header-labels"]')).toBeNull();
  });

  it('renders labels sorted by key immediately before the message-mode badge with title tooltips', () => {
    const host = renderHeaderHost(
      makeAgent({
        labels: { zeta: 'last', alpha: 'first', middle: 'mid' },
      })
    );
    const labelsEl = host.querySelector('[data-testid="agent-header-labels"]');
    expect(labelsEl).not.toBeNull();

    const tags = Array.from(labelsEl!.querySelectorAll(':scope > sl-tag'));
    expect(tags.map((t) => t.textContent?.trim())).toEqual([
      'alpha: first',
      'middle: mid',
      'zeta: last',
    ]);
    expect(tags.map((t) => t.getAttribute('title'))).toEqual([
      'alpha: first',
      'middle: mid',
      'zeta: last',
    ]);
    expect(labelsEl!.querySelector('.header-labels-more')).toBeNull();

    // Positioned immediately left of <scion-message-mode-badge>, which uses
    // the compact small size to match the Current State phase badge.
    const modeBadge = labelsEl!.nextElementSibling;
    expect(modeBadge?.tagName.toLowerCase()).toBe('scion-message-mode-badge');
    expect(modeBadge?.getAttribute('size')).toBe('small');
  });

  it('renders first 3 labels inline and puts all remaining labels in the +N more tooltip', () => {
    const host = renderHeaderHost(
      makeAgent({
        labels: {
          e: 'five',
          b: 'two',
          d: 'four',
          a: 'one',
          c: 'three',
          f: 'six',
        },
      })
    );
    const labelsEl = host.querySelector('[data-testid="agent-header-labels"]')!;
    const inlineTags = Array.from(labelsEl.querySelectorAll(':scope > sl-tag'));
    expect(inlineTags.map((t) => t.textContent?.trim())).toEqual(['a: one', 'b: two', 'c: three']);

    const moreTag = labelsEl.querySelector('.header-labels-more');
    expect(moreTag?.textContent?.trim()).toBe('+3 more');

    const tooltipContent = labelsEl.querySelector('sl-tooltip [slot="content"]');
    expect(tooltipContent).not.toBeNull();
    const lines = Array.from(tooltipContent!.querySelectorAll('div')).map((d) =>
      d.textContent?.trim()
    );
    expect(lines).toEqual(['d: four', 'e: five', 'f: six']);
  });

  it('renders header labels for shell agents even when message-mode badge is absent', () => {
    const host = renderHeaderHost(
      makeAgent({
        harnessConfig: 'shell',
        labels: { env: 'dev' },
      })
    );
    const labelsEl = host.querySelector('[data-testid="agent-header-labels"]');
    expect(labelsEl).not.toBeNull();
    expect(labelsEl!.textContent).toContain('env: dev');
    expect(host.querySelector('scion-message-mode-badge')).toBeNull();
  });

  it('does not render a Labels card in the Configuration tab', () => {
    const el = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    el.agentId = 'a-1';
    (el as unknown as { agent: Agent }).agent = makeAgent({
      labels: { env: 'prod', team: 'core' },
    });
    const tpl = (
      el as unknown as { renderConfigurationTab(): TemplateResult }
    ).renderConfigurationTab();
    const host = document.createElement('div');
    render(tpl, host);
    const titles = Array.from(host.querySelectorAll('.card-title')).map((h) =>
      h.textContent?.trim()
    );
    expect(titles).not.toContain('Labels');
  });

  it('forwards live agent state pose to the shaded hero avatar with animated=false', () => {
    const avatar = {
      family: 'pocket-bots',
      version: '1',
      body: 'pip',
      palette: 'jade',
    } as const;
    const cases: Array<{ phase: Agent['phase']; activity?: Agent['activity']; expected: string }> =
      [
        { phase: 'running', activity: 'idle', expected: 'idle' },
        { phase: 'running', activity: 'executing', expected: 'active' },
        { phase: 'running', activity: 'waiting_for_input', expected: 'waiting' },
        { phase: 'suspended', activity: 'idle', expected: 'suspended' },
        { phase: 'error', activity: 'harness_error', expected: 'error' },
        { phase: 'stopped', activity: 'completed', expected: 'static' },
      ];

    for (const c of cases) {
      const host = renderHeaderHost(makeAgent({ phase: c.phase, activity: c.activity, avatar }));
      const av = host.querySelector('scion-agent-avatar') as HTMLElement & {
        state: string;
        animated: boolean;
        placement: string;
        size: number;
      };
      expect(av, `${c.phase}/${c.activity}`).not.toBeNull();
      expect(av.placement).toBe('hero');
      expect(av.size).toBe(88);
      expect(av.state).toBe(c.expected);
      expect(av.animated).toBe(false);
    }
  });

  describe('header metadata composite Type (ptone/scion#12433)', () => {
    afterEach(() => {
      applyBranding(null);
      document.body.querySelectorAll('div[data-detail-host]').forEach((n) => n.remove());
    });

    function setHeaderBadges(harness: 'on' | 'off', model: 'on' | 'off'): void {
      applyBranding({
        name: 'Scion',
        shortName: 'Scion',
        attribution: 'shown',
        themeColor: '#1e293b',
        agentHarnessBadge: harness,
        agentModelBadge: model,
      });
    }

    it('renders plain template with code-square icon when both toggles are off', () => {
      setHeaderBadges('off', 'off');
      const host = renderHeaderHost(
        makeAgent({ template: 'developer', harnessVendor: 'anthropic', modelSize: 'large' })
      );
      const badge = host.querySelector('.template-badge');
      expect(badge).not.toBeNull();
      expect(badge!.querySelector('scion-agent-type')).toBeNull();
      expect(badge!.querySelector('sl-icon[name="code-square"]')).not.toBeNull();
      expect(badge!.textContent?.trim()).toBe('developer');
    });

    it('renders composite Type in .template-badge across toggle states and omits chip when modelSize is empty', async () => {
      const mountHeader = async (agent: Agent): Promise<HTMLElement> => {
        const host = renderHeaderHost(agent);
        host.dataset.detailHost = '';
        document.body.appendChild(host);
        const typeEl = host.querySelector('.template-badge scion-agent-type') as
          | (HTMLElement & { updateComplete: Promise<unknown> })
          | null;
        expect(typeEl).not.toBeNull();
        await typeEl!.updateComplete;
        return typeEl!;
      };

      // Both on
      setHeaderBadges('on', 'on');
      let typeEl = await mountHeader(
        makeAgent({
          template: 'developer',
          harnessVendor: 'anthropic',
          modelSize: 'auto',
          appliedConfig: { harness: 'claude' } as Agent['appliedConfig'],
        })
      );
      expect(typeEl.shadowRoot?.querySelector('img.mark')).not.toBeNull();
      expect(typeEl.shadowRoot?.querySelector('sl-icon[name="code-square"]')).toBeNull();
      expect(typeEl.shadowRoot?.querySelector('.template')?.textContent).toBe('developer');
      expect(typeEl.shadowRoot?.querySelector('.size')?.textContent).toBe('Auto');

      // Model only: keeps code-square fallback icon
      setHeaderBadges('off', 'on');
      typeEl = await mountHeader(
        makeAgent({ template: 'developer', harnessVendor: 'anthropic', modelSize: 'large' })
      );
      expect(typeEl.shadowRoot?.querySelector('img.mark')).toBeNull();
      expect(typeEl.shadowRoot?.querySelector('sl-icon[name="code-square"]')).not.toBeNull();
      expect(typeEl.shadowRoot?.querySelector('.size')?.textContent).toBe('L');

      // Harness only: omits chip
      setHeaderBadges('on', 'off');
      typeEl = await mountHeader(
        makeAgent({ template: 'developer', harnessVendor: 'anthropic', modelSize: 'large' })
      );
      expect(typeEl.shadowRoot?.querySelector('img.mark')).not.toBeNull();
      expect(typeEl.shadowRoot?.querySelector('.size')).toBeNull();

      // Explicit concrete model (modelSize empty): omits chip even when both on
      setHeaderBadges('on', 'on');
      typeEl = await mountHeader(
        makeAgent({ template: 'developer', harnessVendor: 'anthropic', modelSize: '' })
      );
      expect(typeEl.shadowRoot?.querySelector('img.mark')).not.toBeNull();
      expect(typeEl.shadowRoot?.querySelector('.size')).toBeNull();
    });
  });
});
