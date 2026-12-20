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

import { describe, it, expect, beforeAll, vi } from 'vitest';
import { render, type TemplateResult } from 'lit';

import type { Agent, Project } from '../../shared/types.js';
import { stateManager } from '../../client/state.js';
import { PROVISIONED_ONLY_LABEL } from '../../shared/agent-state-display.js';
import { crumbTuples, type CrumbTuple } from '../../test-utils/crumbs.js';
import { elementStyleRules } from './__fixtures__/css-rules.js';

// chat-thread (imported by agent-detail) pulls in the app entry point,
// which bootstraps the SPA on load; stub it as the header tests do.
// Remove once chat-thread stops importing client/main (chat lane, ptone/scion#3118).
vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));

describe('agent detail layout', () => {
  let rules: Map<string, string>;

  beforeAll(async () => {
    await import('./agent-detail.js');
    rules = elementStyleRules('scion-page-agent-detail');
  }, 30_000);

  it('leaves the header layout to the shared detail header', () => {
    // The wrapping rules live in scion-detail-header (detail-header.test.ts);
    // a page copy would drift from them.
    for (const sel of ['.header', '.header-title', '.header-title-text', '.header h1']) {
      expect(rules.has(sel), sel).toBe(false);
    }
  });

  it('keeps header badges in a compact wrapping row at mid viewport widths', () => {
    // Give the title + avatar column enough basis so actions wrap below before
    // the badges collapse into a one-chip-per-line column beside the avatar.
    const info = rules.get('scion-detail-header::part(info)') ?? '';
    expect(info).toMatch(/flex-basis:\s*26rem/);
    // Label tags flow directly inside the header's wrapping flex row rather
    // than forming a nested flex container that forces breaks before/after.
    const labels = rules.get('.header-labels') ?? '';
    expect(labels).toMatch(/display:\s*contents/);
    const tag = rules.get('.header-labels sl-tag') ?? '';
    expect(tag).toMatch(/max-width:\s*100%/);
    expect(tag).toMatch(/(^|;)\s*min-width:\s*0/);
  });

  it('wraps the template, project and broker links under the name', () => {
    const meta = rules.get('.header-meta') ?? '';
    expect(meta).toMatch(/display:\s*flex/);
    expect(meta).toMatch(/flex-wrap:\s*wrap/);
  });

  it('breaks one long template, project or broker name inside its item', () => {
    for (const sel of ['.template-badge', '.project-link', '.broker-link']) {
      const rule = rules.get(sel) ?? '';
      expect(rule, sel).toMatch(/(^|;)\s*min-width:\s*0/);
      expect(rule, sel).toMatch(/overflow-wrap:\s*anywhere/);
      // The icon keeps its size when the name beside it wraps.
      expect(rules.get(`${sel} sl-icon`) ?? '', sel).toMatch(/flex-shrink:\s*0/);
    }
  });

  it('keeps the message-mode select inside its column', () => {
    expect(rules.get('.messaging-grid') ?? '').toMatch(/flex-wrap:\s*wrap/);
    const column = rules.get('.messaging-grid .messaging-mode') ?? '';
    expect(column).toMatch(/flex:\s*1 1 280px/);
    expect(column).toMatch(/min-width:\s*0/);
    // The cap is on the select, not the column, so a read-only mode
    // description can use the full column width.
    expect(column).not.toMatch(/max-width/);
    const select = rules.get('.messaging-mode sl-select') ?? '';
    expect(select).toMatch(/(^|;)\s*width:\s*100%/);
    expect(select).toMatch(/max-width:\s*360px/);
    // The select used to force itself wider than its column with an inline
    // min-width; it now takes its width from the stylesheet only.
    const el = renderMessagingCard(
      makeAgent({ _capabilities: { actions: ['read', 'set_message_mode'] } })
    ).querySelector('sl-select');
    expect(el).not.toBeNull();
    expect(el!.hasAttribute('style')).toBe(false);
  });

  it('lets a read-only mode description fill the mode column', () => {
    const column = renderMessagingCard(
      makeAgent({ messageMode: 'project', _capabilities: { actions: ['read'] } })
    ).querySelector('.messaging-grid > .messaging-mode');
    expect(column).not.toBeNull();
    expect(column!.querySelector('sl-select')).toBeNull();
    expect(column!.querySelector('scion-message-mode-badge')).not.toBeNull();
    // Nothing inside the column caps its width inline.
    for (const node of Array.from(column!.querySelectorAll('[style]'))) {
      expect(node.getAttribute('style')).not.toMatch(/max-width/);
    }
  });

  it('renders the Messages tab shared conversations panel with Conversations|Log toggle', () => {
    expect(rules.get('.shared-conversations-list') ?? '').toMatch(/display:\s*flex/);
    const el = document.createElement('scion-page-agent-detail');
    Object.assign(el, { agentId: 'a-1', agent: makeAgent({}) });
    Object.defineProperty(el, 'nativeChatEnabled', { get: () => true });
    const host = document.createElement('div');
    render(
      (el as unknown as { renderMessagesPanel: () => TemplateResult }).renderMessagesPanel(),
      host
    );
    expect(host.querySelector('scion-chat-thread')).toBeNull();
    const toggle = host.querySelector('sl-radio-group.messages-view-toggle');
    expect(toggle).not.toBeNull();
    expect(toggle!.getAttribute('value')).toBe('conversations');
    const panel = host.querySelector('[data-testid="shared-conversations-panel"]');
    expect(panel).not.toBeNull();
    expect(host.querySelector('scion-agent-message-viewer')).not.toBeNull();
  });

  /** Render one of the page's template methods for `agent`. */
  function renderPart(agent: Agent, method: 'renderHeader' | 'renderMessagingCard'): HTMLElement {
    const el = document.createElement('scion-page-agent-detail');
    (el as unknown as { agentId: string }).agentId = agent.id;
    (el as unknown as { agent: Agent }).agent = agent;
    const tpl = (el as unknown as Record<typeof method, () => TemplateResult>)[method]();
    const host = document.createElement('div');
    render(tpl, host);
    return host;
  }
  const renderHeader = (agent: Agent): HTMLElement => renderPart(agent, 'renderHeader');
  const renderMessagingCard = (agent: Agent): HTMLElement =>
    renderPart(agent, 'renderMessagingCard');

  function makeAgent(overrides: Partial<Agent>): Agent {
    return {
      id: 'a-1',
      name: 'a-very-long-agent-name-that-will-not-fit-on-one-line-beside-its-badges',
      projectId: 'p-1',
      template: 't',
      phase: 'running',
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
      messageMode: 'project',
      _capabilities: { actions: ['read'] },
      ...overrides,
    } as Agent;
  }

  // Every header badge state, including the provisioned-not-started label
  // from ptone/scion#2929, must sit in the wrapping row after the name.
  const states: Array<[string, Partial<Agent>]> = [
    ['running', { phase: 'running', activity: 'thinking' }],
    ['provisioned, not started', { phase: 'created', provisionedOnly: true }],
    ['stopped', { phase: 'stopped' }],
    [
      'deleting',
      {
        phase: 'running',
        deletion: {
          state: 'deleting',
          soft: false,
          claim: 1,
          startedAt: '2026-01-01T00:00:00Z',
          leaseExpiresAt: '2999-01-01T00:00:00Z',
        },
      },
    ],
  ];

  /** The page's scion-detail-header and its unslotted (badge) children. */
  function headerParts(agent: Agent): { header: Element; badges: Element[] } {
    const host = renderHeader(agent);
    const headers = host.querySelectorAll('scion-detail-header');
    expect(headers).toHaveLength(1);
    const header = headers[0];
    return { header, badges: Array.from(header.children).filter((c) => !c.hasAttribute('slot')) };
  }

  it.each(states)(
    'puts every badge in the wrapping row after the name (%s)',
    (_label, overrides) => {
      const agent = makeAgent(overrides);
      const { header, badges } = headerParts(agent);
      expect((header as HTMLElement & { heading: string }).heading).toBe(agent.name);
      // Unslotted children go to the default slot, the wrapping row after the
      // h1, so no badge can float beside a multi-line name.
      expect(badges.map((c) => c.tagName.toLowerCase())).toEqual([
        'scion-status-badge',
        'scion-deletion-badge',
        'scion-authority-badge',
        'scion-message-mode-badge',
      ]);
      expect(header.querySelector(':scope > sl-icon[slot="icon"]')?.getAttribute('name')).toBe(
        'cpu'
      );
      expect(header.querySelector(':scope > .header-meta')?.getAttribute('slot')).toBe('meta');
      expect(header.querySelector(':scope > .header-actions')?.getAttribute('slot')).toBe(
        'actions'
      );
    }
  );

  // The breadcrumb sits in the header's back slot (ptone/scion#8281); its
  // parent trail follows the agent's project (or Agents when unknown).
  const AGENT_NAME = 'a-very-long-agent-name-that-will-not-fit-on-one-line-beside-its-badges';
  it.each<[string, Record<string, unknown> | null, Partial<Agent>, CrumbTuple[]]>([
    [
      'without a project',
      null,
      {},
      [
        ['Agents', '/agents'],
        [AGENT_NAME, undefined],
      ],
    ],
    [
      'with a project',
      { id: 'p-1', name: 'Payments' },
      {},
      [
        ['Projects', '/projects'],
        ['Payments', '/projects/p-1'],
        [AGENT_NAME, undefined],
      ],
    ],
    [
      'with project slug fallback when name is blank',
      { id: 'p-1', name: '  ', slug: 'payments-api' },
      {},
      [
        ['Projects', '/projects'],
        ['payments-api', '/projects/p-1'],
        [AGENT_NAME, undefined],
      ],
    ],
    [
      'with project missing both name and slug',
      { id: 'p-1', name: '', slug: '' },
      {},
      [
        ['Projects', '/projects'],
        ['p-1', '/projects/p-1'],
        [AGENT_NAME, undefined],
      ],
    ],
    [
      'with agent project fallback when project fetch failed',
      null,
      { projectId: 'p-1', project: 'Checkout' },
      [
        ['Projects', '/projects'],
        ['Checkout', '/projects/p-1'],
        [AGENT_NAME, undefined],
      ],
    ],
    [
      'with agent projectSlug fallback when agent.project is absent',
      null,
      { projectId: 'p-1', projectSlug: 'checkout-svc' },
      [
        ['Projects', '/projects'],
        ['checkout-svc', '/projects/p-1'],
        [AGENT_NAME, undefined],
      ],
    ],
    [
      'URL-encodes project.id with special characters',
      { id: 'org/p 1', name: 'Payments' },
      {},
      [
        ['Projects', '/projects'],
        ['Payments', '/projects/org%2Fp%201'],
        [AGENT_NAME, undefined],
      ],
    ],
    [
      'URL-encodes agent.projectId with special characters',
      null,
      { projectId: 'org/p 2', project: 'Checkout' },
      [
        ['Projects', '/projects'],
        ['Checkout', '/projects/org%2Fp%202'],
        [AGENT_NAME, undefined],
      ],
    ],
  ])('hands the breadcrumb to the back slot (%s)', (_label, project, agentOverrides, expected) => {
    const el = document.createElement('scion-page-agent-detail');
    Object.assign(el, { agentId: 'a-1', agent: makeAgent(agentOverrides), project });
    const host = document.createElement('div');
    render((el as unknown as { renderHeader: () => TemplateResult }).renderHeader(), host);
    const back = host.querySelectorAll('scion-detail-header > [slot="back"]');
    expect(Array.from(back).map((n) => n.tagName.toLowerCase())).toEqual(['scion-breadcrumb']);
    expect(crumbTuples(host)).toEqual(expected);
  });

  it('uses projectLabelNow on cold load when agent.projectId is cached in stateManager', () => {
    const internal = stateManager as unknown as { state: { projects: Map<string, Project> } };
    stateManager.seedProjects([
      {
        id: 'p-cached',
        name: 'Cached Payments',
        slug: 'cached-payments',
        path: '/tmp/p-cached',
        status: 'active',
        agentCount: 0,
      },
    ]);
    try {
      const el = document.createElement('scion-page-agent-detail');
      Object.assign(el, {
        agentId: 'a-1',
        agent: makeAgent({ projectId: 'p-cached' }),
        project: null,
      });
      const host = document.createElement('div');
      render((el as unknown as { renderHeader: () => TemplateResult }).renderHeader(), host);
      expect(crumbTuples(host)).toEqual([
        ['Projects', '/projects'],
        ['Cached Payments', '/projects/p-cached'],
        [AGENT_NAME, undefined],
      ]);
    } finally {
      internal.state.projects.clear();
    }
  });

  it('renders an ancestor-only breadcrumb in loading, error, and deleted states', () => {
    for (const [stateName, overrides, expected] of [
      ['loading', { loading: true }, [['Agents', '/agents']]],
      ['error', { loading: false, error: 'boom' }, [['Agents', '/agents']]],
      [
        'deleted with project',
        { deleted: true, project: { id: 'p-1', name: 'Payments' } },
        [
          ['Projects', '/projects'],
          ['Payments', '/projects/p-1'],
        ],
      ],
    ] as Array<[string, Record<string, unknown>, CrumbTuple[]]>) {
      const el = document.createElement('scion-page-agent-detail');
      Object.assign(el, { agentId: 'a-1', ...overrides });
      const host = document.createElement('div');
      render((el as unknown as { render: () => TemplateResult }).render(), host);
      expect(host.querySelectorAll('scion-breadcrumb'), stateName).toHaveLength(1);
      expect(crumbTuples(host), stateName).toEqual(expected);
      expect(host.querySelector('a.back-link, scion-back-link'), stateName).toBeNull();
    }
  });

  it('keeps no copy of the back-link CSS', () => {
    for (const sel of ['.back-link', '.back-link:hover']) expect(rules.has(sel), sel).toBe(false);
  });

  it('keeps the provisioned-not-started label in the wrapping row', () => {
    const { badges } = headerParts(makeAgent({ phase: 'created', provisionedOnly: true }));
    expect(badges[0].getAttribute('label')).toBe(PROVISIONED_ONLY_LABEL);
  });
});
