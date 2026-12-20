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

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { LitElement, html } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import type { Agent, AgentLifecycleAction } from '../../shared/types.js';
import {
  NEVER_SUSPEND_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import {
  AgentListControls,
  agentListStyles,
  type AgentActionsLayout,
} from './agent-list-controls.js';

const showConfirmMock = vi.fn<(...args: unknown[]) => Promise<boolean>>();

vi.mock('./confirm-dialog.js', () => ({
  showConfirm: (...args: unknown[]): Promise<boolean> => showConfirmMock(...args),
}));

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

@customElement('test-agent-controls-host')
class TestAgentControlsHost extends LitElement {
  static override styles = agentListStyles;

  @property({ attribute: false }) agent!: Agent;
  @property({ type: Boolean }) busy = false;
  @property({ type: Boolean }) deleting = false;
  @property({ type: String }) layout: AgentActionsLayout = 'card';

  runs: Array<{ id: string; action: AgentLifecycleAction; event: MouseEvent }> = [];

  controls = new AgentListControls(this, (id, action, event) => {
    this.runs.push({ id, action, event });
  });

  override render(): ReturnType<typeof html> {
    return html`
      <div class=${this.controls.actionClass}>
        ${this.controls.renderActions(this.agent, this.busy, this.deleting, this.layout)}
      </div>
      ${this.controls.renderDialog()}
    `;
  }
}

function makeAgent(overrides: Partial<Agent> = {}): Agent {
  return {
    id: 'agent-1',
    slug: 'alpha',
    name: 'alpha',
    template: 'default',
    phase: 'running',
    activity: 'idle',
    status: 'running',
    projectId: 'proj-1',
    created: '2026-01-01T00:00:00Z',
    updated: '2026-01-01T00:00:00Z',
    _capabilities: { actions: ['read', 'attach', 'lifecycle', 'delete', 'message'] },
    ...overrides,
  };
}

async function mountHost(
  agent: Agent,
  opts: { layout?: AgentActionsLayout; busy?: boolean; deleting?: boolean } = {}
): Promise<TestAgentControlsHost> {
  const host = document.createElement('test-agent-controls-host') as TestAgentControlsHost;
  host.agent = agent;
  host.layout = opts.layout ?? 'card';
  host.busy = opts.busy ?? false;
  host.deleting = opts.deleting ?? false;
  document.body.appendChild(host);
  await host.updateComplete;
  return host;
}

describe('AgentListControls.renderActions', () => {
  beforeEach(() => {
    showConfirmMock.mockReset();
    showConfirmMock.mockResolvedValue(false);
    resetServerFlagStateForTests();
  });

  afterEach(() => {
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
  });

  it('renders Suspend, Stop and Delete inline with tooltips and accessible labels on cards, with no More menu', async () => {
    const host = await mountHost(makeAgent(), { layout: 'card' });
    const root = host.shadowRoot!;

    expect(root.querySelector('.agent-more')).toBeNull();
    expect(root.querySelector('.agent-menu')).toBeNull();

    const message = root.querySelector<HTMLButtonElement>('.agent-message');
    expect(message?.getAttribute('aria-label')).toBe('Message alpha');
    expect(root.querySelector('.agent-terminal')?.getAttribute('title')).toBe('Terminal');

    const suspend = root.querySelector<HTMLButtonElement>('[data-action="suspend"]');
    expect(suspend).not.toBeNull();
    expect(suspend?.getAttribute('title')).toBe('Suspend');
    expect(suspend?.getAttribute('aria-label')).toBe('Suspend alpha');
    expect(suspend?.querySelector('sl-icon')?.getAttribute('name')).toBe('pause-circle');

    const stop = root.querySelector<HTMLButtonElement>('[data-action="stop"]');
    expect(stop).not.toBeNull();
    expect(stop?.getAttribute('title')).toBe('Stop');
    expect(stop?.getAttribute('aria-label')).toBe('Stop alpha');
    expect(stop?.querySelector('sl-icon')?.getAttribute('name')).toBe('stop-circle');

    const del = root.querySelector<HTMLButtonElement>('[data-action="delete"]');
    expect(del).not.toBeNull();
    expect(del?.getAttribute('title')).toBe('Delete');
    expect(del?.getAttribute('aria-label')).toBe('Delete alpha');
    expect(del?.querySelector('sl-icon')?.getAttribute('name')).toBe('trash');

    suspend!.click();
    stop!.click();
    del!.click();
    expect(host.runs.map((r) => [r.id, r.action])).toEqual([
      ['agent-1', 'suspend'],
      ['agent-1', 'stop'],
      ['agent-1', 'delete'],
    ]);
  });

  it('omits lifecycle and delete actions on cards when capabilities are absent', async () => {
    const host = await mountHost(
      makeAgent({
        _capabilities: { actions: ['read'] },
      }),
      { layout: 'card' }
    );
    const root = host.shadowRoot!;

    expect(root.querySelector('.agent-more')).toBeNull();
    expect(root.querySelector('.agent-play')).toBeNull();
    expect(root.querySelector('[data-action="suspend"]')).toBeNull();
    expect(root.querySelector('[data-action="stop"]')).toBeNull();
    expect(root.querySelector('[data-action="force-resume"]')).toBeNull();
    expect(root.querySelector('[data-action="delete"]')).toBeNull();
    expect(root.querySelector('.agent-message')).toBeNull();
    expect(root.querySelector('.agent-terminal')).toBeNull();
  });

  it('shows only Delete inline on a card when delete is allowed without lifecycle', async () => {
    const host = await mountHost(
      makeAgent({
        _capabilities: { actions: ['read', 'delete'] },
      }),
      { layout: 'card' }
    );
    const root = host.shadowRoot!;

    expect(root.querySelector('.agent-more')).toBeNull();
    expect(root.querySelector('[data-action="suspend"]')).toBeNull();
    expect(root.querySelector('[data-action="stop"]')).toBeNull();
    expect(root.querySelector('[data-action="delete"]')).not.toBeNull();
  });

  it('shows Resume (best effort) inline on error cards and Force suspend when never-suspend is active', async () => {
    setFeatureFlag(NEVER_SUSPEND_FLAG, true);
    const host = await mountHost(
      makeAgent({
        phase: 'running',
        suspendPolicy: 'never',
      }),
      { layout: 'card' }
    );
    const root = host.shadowRoot!;
    const forceSuspend = root.querySelector<HTMLButtonElement>('[data-action="suspend"]');
    expect(forceSuspend?.getAttribute('title')).toBe('Force suspend');
    expect(forceSuspend?.getAttribute('aria-label')).toBe('Force suspend alpha');

    host.agent = makeAgent({ phase: 'error' });
    await host.updateComplete;
    expect(root.querySelector('[data-action="suspend"]')).toBeNull();
    expect(root.querySelector('[data-action="stop"]')).toBeNull();
    expect(root.querySelector('.agent-play[title="Start"]')).not.toBeNull();
    const forceResume = root.querySelector<HTMLButtonElement>('[data-action="force-resume"]');
    expect(forceResume?.getAttribute('title')).toBe('Resume (best effort)');
    expect(forceResume?.getAttribute('aria-label')).toBe('Resume (best effort) alpha');
    expect(forceResume?.querySelector('sl-icon')?.getAttribute('name')).toBe('arrow-clockwise');
  });

  it('disables inline card buttons while busy and hides all actions while deleting', async () => {
    const host = await mountHost(makeAgent(), { layout: 'card', busy: true });
    const root = host.shadowRoot!;
    for (const action of ['suspend', 'stop', 'delete']) {
      expect(root.querySelector<HTMLButtonElement>(`[data-action="${action}"]`)?.disabled).toBe(
        true
      );
    }

    host.deleting = true;
    await host.updateComplete;
    expect(root.querySelectorAll('button')).toHaveLength(0);
  });

  it('preserves messageability denial tooltip and disabled state on cards', async () => {
    const host = await mountHost(
      makeAgent({
        _messageability: { canMessage: false, reason: 'mode_owner_only' },
      }),
      { layout: 'card' }
    );
    const root = host.shadowRoot!;
    const messageBtn = root.querySelector<HTMLButtonElement>('.agent-message');
    expect(messageBtn?.getAttribute('aria-disabled')).toBe('true');
    const tooltip = messageBtn?.closest('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toBe('alpha only accepts messages from its owner.');
  });

  it('keeps the More menu for list rows (default and explicit list layout)', async () => {
    const host = await mountHost(makeAgent(), { layout: 'list' });
    const root = host.shadowRoot!;

    const more = root.querySelector<HTMLButtonElement>('.agent-more');
    expect(more).not.toBeNull();
    expect(root.querySelector('[data-action="suspend"]')).toBeNull();
    expect(root.querySelector('[data-action="stop"]')).toBeNull();
    expect(root.querySelector('[data-action="delete"]')).toBeNull();

    more!.click();
    await host.updateComplete;
    expect(root.querySelector('.agent-menu [data-action="suspend"]')).not.toBeNull();
    expect(root.querySelector('.agent-menu [data-action="stop"]')).not.toBeNull();
    expect(root.querySelector('.agent-menu [data-action="delete"]')).not.toBeNull();
  });

  it('does not reuse a focused inline button for a different action after a live phase change', async () => {
    const host = await mountHost(makeAgent({ phase: 'running' }), { layout: 'card' });
    const root = host.shadowRoot!;

    const suspendBtn = root.querySelector<HTMLButtonElement>('[data-action="suspend"]')!;
    const originalDeleteBtn = root.querySelector<HTMLButtonElement>('[data-action="delete"]')!;
    suspendBtn.focus();
    expect(root.activeElement).toBe(suspendBtn);

    // Live update transitions agent to stopped: Suspend and Stop disappear, Delete remains.
    host.agent = makeAgent({ phase: 'stopped' });
    await host.updateComplete;

    const deleteBtnAfter = root.querySelector<HTMLButtonElement>('[data-action="delete"]')!;
    expect(suspendBtn.isConnected).toBe(false);
    expect(deleteBtnAfter).toBe(originalDeleteBtn);
    expect(deleteBtnAfter).not.toBe(suspendBtn);
    expect(root.activeElement).not.toBe(deleteBtnAfter);
  });

  it('does not silently relabel a focused Suspend button to Force suspend on live update', async () => {
    setFeatureFlag(NEVER_SUSPEND_FLAG, true);
    const host = await mountHost(makeAgent({ phase: 'running' }), { layout: 'card' });
    const root = host.shadowRoot!;

    const suspendBtn = root.querySelector<HTMLButtonElement>('[data-action="suspend"]')!;
    suspendBtn.focus();
    expect(root.activeElement).toBe(suspendBtn);

    host.agent = makeAgent({ phase: 'running', suspendPolicy: 'never' });
    await host.updateComplete;

    const forceSuspendBtn = root.querySelector<HTMLButtonElement>('[data-action="suspend"]')!;
    expect(suspendBtn.isConnected).toBe(false);
    expect(forceSuspendBtn).not.toBe(suspendBtn);
    expect(forceSuspendBtn.getAttribute('title')).toBe('Force suspend');
    expect(root.activeElement).not.toBe(forceSuspendBtn);
  });
});

describe('Agent card Delete confirmation on scion-page-agents', () => {
  beforeAll(async () => {
    await import('../pages/agents.js');
  });

  beforeEach(() => {
    showConfirmMock.mockReset();
    showConfirmMock.mockResolvedValue(false);
    localStorage.setItem('scion-view-agents', 'grid');
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
    localStorage.removeItem('scion-view-agents');
  });

  it('clicking inline Delete on an agent card asks for confirmation before issuing DELETE', async () => {
    const deletes: string[] = [];
    const running = makeAgent({ id: 'a-card', name: 'card-agent' });
    vi.stubGlobal(
      'EventSource',
      class {
        addEventListener(): void {}
        close(): void {}
      }
    );
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        if (init?.method === 'DELETE') {
          deletes.push(url);
          return Promise.resolve(new Response('{}', { status: 204 }));
        }
        if (url.includes('/api/v1/agents')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: [running],
                totalCount: 1,
                stats: { total: 1, running: 1 },
                _capabilities: { actions: ['create'] },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({ projects: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-agents') as LitElement;
    document.body.appendChild(el);

    let deleteBtn: HTMLButtonElement | null = null;
    await vi.waitFor(() => {
      deleteBtn =
        el.shadowRoot?.querySelector<HTMLButtonElement>('.agent-card [data-action="delete"]') ??
        null;
      expect(deleteBtn).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('.agent-card .agent-more')).toBeNull();

    // Declining confirmation sends no DELETE request.
    deleteBtn!.click();
    await vi.waitFor(() => {
      expect(showConfirmMock).toHaveBeenCalledTimes(1);
    });
    expect(deletes).toEqual([]);
  });
});
