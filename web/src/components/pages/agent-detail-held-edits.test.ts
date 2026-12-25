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
 * Agent detail Configuration tab: Held-edits card (with Discard and phase
 * actions) and the additional Configuration fields (thinking level, container
 * user, collapsed prompts, resources, timezone) (ptone/scion#3977).
 */

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import { render, nothing, type TemplateResult } from 'lit';

import type {
  Agent,
  AgentAppliedConfig,
  AgentInlineConfig,
  AgentResourceSpec,
} from '../../shared/types.js';
import { hubEditability } from '../../shared/__fixtures__/agent-editability.js';
import { AGENT_EDIT_HELD_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';

vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));

const apiFetchMock = vi.fn();
vi.mock('../../client/api.js', () => ({
  apiFetch: (...args: unknown[]) => apiFetchMock(...args),
  extractApiError: async (res: Response, fallback: string): Promise<string> => {
    try {
      const body = (await res.json()) as { error?: { message?: string } };
      return body.error?.message || fallback;
    } catch {
      return fallback;
    }
  },
}));

const toastMock = vi.fn();
vi.mock('../../utils/toast.js', () => ({
  showToast: (...args: unknown[]) => toastMock(...args),
}));

type DetailInternals = {
  agentId: string;
  agent: Agent | null;
  discardPendingError: string | null;
  renderHeldEditsCard(agent: Agent): TemplateResult | typeof nothing;
  renderHarnessModelCard(
    agent: Agent,
    cfg: AgentAppliedConfig | undefined,
    inline: AgentInlineConfig | undefined
  ): TemplateResult;
  renderRuntimeCard(agent: Agent, inline: AgentInlineConfig | undefined): TemplateResult;
  renderResourcesCard(resources: AgentResourceSpec | undefined): TemplateResult | typeof nothing;
  renderPromptsCard(inline: AgentInlineConfig | undefined): TemplateResult | typeof nothing;
  handleDiscardPendingConfig(): Promise<void>;
  backgroundRefresh(): void;
  handleAction(action: string): Promise<void>;
  openReincarnateDialog(): void;
};

function makeAgent(extra: Partial<Agent> = {}): Agent {
  return {
    id: 'agent-1',
    name: 'worker',
    projectId: 'proj-1',
    template: 'default',
    phase: 'running',
    stateVersion: 7,
    appliedConfig: {
      model: 'claude-sonnet',
      thinkingLevel: 50,
      explicitTimezone: 'America/Los_Angeles',
      inlineConfig: {
        model: 'claude-sonnet',
        thinking_level: 50,
        max_turns: 20,
        user: 'scion',
        system_prompt: 'Always verify tests.',
        agent_instructions: 'Keep commits atomic.',
        resources: {
          requests: { cpu: '500m', memory: '1Gi' },
          limits: { cpu: '2', memory: '4Gi' },
          disk: '10Gi',
        },
      },
    },
    editability: hubEditability('running', {
      'config.max_turns': { tier: 'T1', disposition: 'held' },
      'config.system_prompt': { tier: 'T2', disposition: 'reincarnate' },
    }),
    _capabilities: { actions: ['read', 'update', 'lifecycle', 'attach'] },
    ...extra,
  } as Agent;
}

function createHost(agent: Agent): DetailInternals {
  const el = document.createElement('scion-page-agent-detail') as unknown as DetailInternals;
  el.agentId = agent.id;
  el.agent = agent;
  el.backgroundRefresh = vi.fn();
  return el;
}

function renderTemplate(tpl: TemplateResult | typeof nothing): HTMLElement {
  const container = document.createElement('div');
  render(tpl, container);
  return container;
}

beforeAll(async () => {
  await import('./agent-detail.js');
}, 30_000);

beforeEach(() => {
  apiFetchMock.mockReset();
  toastMock.mockReset();
  setFeatureFlag(AGENT_EDIT_HELD_FLAG, true);
});

afterEach(() => {
  delete window.__SCION_FEATURES__;
});

describe('agent detail Held-edits card (ptone/scion#3977)', () => {
  it('renders nothing when pendingConfig is absent or empty, or when hub.agent_edit_held is off', () => {
    const plain = createHost(makeAgent());
    expect(
      renderTemplate(plain.renderHeldEditsCard(plain.agent!)).querySelector(
        '[data-testid="held-edits-card"]'
      )
    ).toBeNull();

    const withPending = createHost(
      makeAgent({
        pendingConfig: { config: { max_turns: 40 }, savedByName: 'Alice' },
      })
    );
    setFeatureFlag(AGENT_EDIT_HELD_FLAG, false);
    expect(
      renderTemplate(withPending.renderHeldEditsCard(withPending.agent!)).querySelector(
        '[data-testid="held-edits-card"]'
      )
    ).toBeNull();
  });

  it('shows field -> current -> pending, saver, time, Edit, Discard, and Stop for running T1 held edits', () => {
    const agent = makeAgent({
      phase: 'running',
      pendingConfig: {
        config: { max_turns: 40 },
        savedBy: 'user:u-1',
        savedByName: 'Alice',
        savedAt: '2026-10-20T12:00:00Z',
      },
    });
    const host = createHost(agent);
    const dom = renderTemplate(host.renderHeldEditsCard(agent));

    expect(dom.querySelector('[data-testid="held-edits-card"]')).not.toBeNull();
    const meta = dom.querySelector('[data-testid="held-edits-meta"]')?.textContent ?? '';
    expect(meta).toContain('Saved by Alice');

    const row = dom.querySelector('[data-testid="held-edit-row"][data-key="config.max_turns"]')!;
    expect(row.textContent).toContain('Max turns');
    expect(row.querySelector('[data-testid="held-edit-current"]')?.textContent?.trim()).toBe('20');
    expect(row.querySelector('[data-testid="held-edit-pending"]')?.textContent?.trim()).toBe('40');
    expect(row.querySelector('[data-testid="held-edit-needs-reincarnation"]')).toBeNull();

    expect(dom.querySelector('[data-testid="held-edits-edit"]')?.getAttribute('href')).toBe(
      '/agents/agent-1/edit'
    );
    expect(dom.querySelector('[data-testid="held-edits-discard"]')).not.toBeNull();
    expect(dom.querySelector('[data-testid="held-edits-phase-action"]')?.textContent).toContain(
      'Stop'
    );
    expect(dom.querySelector('[data-testid="held-edits-reincarnate"]')).toBeNull();
  });

  it('marks held T2 edits on a stopped agent as "needs reincarnation" and offers Reincarnate', () => {
    const agent = makeAgent({
      phase: 'stopped',
      editability: hubEditability('stopped'),
      pendingConfig: {
        config: { system_prompt: 'Be terse.' },
        savedBy: 'user:u-2',
        savedAt: '2026-10-20T12:00:00Z',
      },
    });
    const host = createHost(agent);
    const dom = renderTemplate(host.renderHeldEditsCard(agent));

    const row = dom.querySelector(
      '[data-testid="held-edit-row"][data-key="config.system_prompt"]'
    )!;
    expect(
      row.querySelector('[data-testid="held-edit-needs-reincarnation"]')?.textContent
    ).toContain('needs reincarnation');
    expect(row.querySelector('[data-testid="held-edit-current"]')?.textContent?.trim()).toBe(
      'Always verify tests.'
    );
    expect(row.querySelector('[data-testid="held-edit-pending"]')?.textContent?.trim()).toBe(
      'Be terse.'
    );
    expect(dom.querySelector('[data-testid="held-edits-meta"]')?.textContent).toContain('user:u-2');
    expect(dom.querySelector('[data-testid="held-edits-reincarnate"]')?.textContent).toContain(
      'Reincarnate'
    );
    expect(dom.querySelector('[data-testid="held-edits-phase-action"]')).toBeNull();
  });

  it('offers Start for stopped T1 edits and Resume for suspended T1 edits', () => {
    const stopped = makeAgent({
      phase: 'stopped',
      editability: hubEditability('stopped'),
      pendingConfig: { config: { max_turns: 30 } },
    });
    const stoppedDom = renderTemplate(createHost(stopped).renderHeldEditsCard(stopped));
    expect(
      stoppedDom.querySelector('[data-testid="held-edits-phase-action"]')?.textContent
    ).toContain('Start');

    const suspended = makeAgent({
      phase: 'suspended',
      editability: hubEditability('suspended'),
      pendingConfig: { config: { max_turns: 30 } },
    });
    const suspendedDom = renderTemplate(createHost(suspended).renderHeldEditsCard(suspended));
    expect(
      suspendedDom.querySelector('[data-testid="held-edits-phase-action"]')?.textContent
    ).toContain('Resume');
  });

  it('Discard calls DELETE /api/v1/agents/{id}/pending-config with stateVersion and clears the card', async () => {
    const agent = makeAgent({
      stateVersion: 7,
      pendingConfig: { config: { max_turns: 40 }, savedByName: 'Alice' },
    });
    const host = createHost(agent);
    apiFetchMock.mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: () =>
        Promise.resolve({ id: 'agent-1', stateVersion: 8, discarded: ['config.max_turns'] }),
    });

    await host.handleDiscardPendingConfig();

    expect(apiFetchMock).toHaveBeenCalledWith(
      '/api/v1/agents/agent-1/pending-config?stateVersion=7',
      { method: 'DELETE' }
    );
    expect(host.agent?.pendingConfig).toBeNull();
    expect(host.agent?.stateVersion).toBe(8);
    expect(toastMock).toHaveBeenCalledWith('Held edits discarded.', 'success');
    expect(host.backgroundRefresh).toHaveBeenCalled();

    const domAfter = renderTemplate(host.renderHeldEditsCard(host.agent!));
    expect(domAfter.querySelector('[data-testid="held-edits-card"]')).toBeNull();
  });

  it('handles 409 conflict on Discard by showing error and refreshing', async () => {
    const agent = makeAgent({
      stateVersion: 7,
      pendingConfig: { config: { max_turns: 40 } },
    });
    const host = createHost(agent);
    apiFetchMock.mockResolvedValueOnce({
      ok: false,
      status: 409,
      json: () =>
        Promise.resolve({ error: { message: 'Version conflict - resource was modified' } }),
    });

    await host.handleDiscardPendingConfig();

    expect(host.agent?.pendingConfig).not.toBeNull();
    expect(host.discardPendingError).toBe('Version conflict - resource was modified');
    expect(host.backgroundRefresh).toHaveBeenCalled();

    const dom = renderTemplate(host.renderHeldEditsCard(host.agent!));
    expect(dom.querySelector('[data-testid="held-edits-error"]')?.textContent).toContain(
      'Version conflict'
    );
  });
});

describe('agent detail Configuration tab additional fields (ptone/scion#3977)', () => {
  it('renders thinking level in Harness & Model card', () => {
    const agent = makeAgent();
    const host = createHost(agent);
    const dom = renderTemplate(
      host.renderHarnessModelCard(agent, agent.appliedConfig, agent.appliedConfig?.inlineConfig)
    );
    const item = dom.querySelector('[data-testid="config-thinking-level"]');
    expect(item?.textContent).toContain('Thinking Level');
    expect(item?.textContent).toContain('50');
  });

  it('renders container user and timezone (pinned and resolved) in Runtime Environment card', () => {
    const pinnedAgent = makeAgent();
    const host1 = createHost(pinnedAgent);
    const dom1 = renderTemplate(
      host1.renderRuntimeCard(pinnedAgent, pinnedAgent.appliedConfig?.inlineConfig)
    );
    expect(dom1.querySelector('[data-testid="config-container-user"]')?.textContent).toContain(
      'scion'
    );
    expect(dom1.querySelector('[data-testid="config-timezone"]')?.textContent).toContain(
      'America/Los_Angeles (pinned)'
    );

    const resolvedAgent = makeAgent({
      appliedConfig: { inlineConfig: {} },
      resolvedTimezone: 'Europe/London',
      timezoneSource: 'user',
    });
    const host2 = createHost(resolvedAgent);
    const dom2 = renderTemplate(
      host2.renderRuntimeCard(resolvedAgent, resolvedAgent.appliedConfig?.inlineConfig)
    );
    expect(dom2.querySelector('[data-testid="config-timezone"]')?.textContent).toContain(
      'Europe/London (user TZ setting)'
    );
  });

  it('renders resources card when resources are configured and hides it when empty', () => {
    const agent = makeAgent();
    const host = createHost(agent);
    const dom = renderTemplate(
      host.renderResourcesCard(agent.appliedConfig?.inlineConfig?.resources)
    );
    const card = dom.querySelector('[data-testid="config-resources-card"]');
    expect(card).not.toBeNull();
    expect(card?.textContent).toContain('500m');
    expect(card?.textContent).toContain('1Gi');
    expect(card?.textContent).toContain('2');
    expect(card?.textContent).toContain('4Gi');
    expect(card?.textContent).toContain('10Gi');

    const emptyDom = renderTemplate(host.renderResourcesCard({}));
    expect(emptyDom.querySelector('[data-testid="config-resources-card"]')).toBeNull();
  });

  it('renders collapsed prompts card with System Prompt and Agent Instructions', () => {
    const agent = makeAgent();
    const host = createHost(agent);
    const dom = renderTemplate(host.renderPromptsCard(agent.appliedConfig?.inlineConfig));
    const card = dom.querySelector('[data-testid="config-prompts-card"]');
    expect(card).not.toBeNull();

    const sysPrompt = card?.querySelector('[data-testid="config-system-prompt"]');
    expect(sysPrompt?.tagName.toLowerCase()).toBe('sl-details');
    expect(sysPrompt?.hasAttribute('open')).toBe(false);
    expect(sysPrompt?.textContent).toContain('Always verify tests.');

    const instructions = card?.querySelector('[data-testid="config-agent-instructions"]');
    expect(instructions?.tagName.toLowerCase()).toBe('sl-details');
    expect(instructions?.hasAttribute('open')).toBe(false);
    expect(instructions?.textContent).toContain('Keep commits atomic.');

    const emptyDom = renderTemplate(host.renderPromptsCard({}));
    expect(emptyDom.querySelector('[data-testid="config-prompts-card"]')).toBeNull();
  });
});
