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

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import type { Agent } from '../../shared/types.js';
import type { ScionPageAgentDetail } from './agent-detail.js';
import {
  AGENT_SECRETS_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
  TOKENOMICS_OPERATIONAL_QUOTAS_FLAG,
  TOKENOMICS_TOKEN_BUDGETS_FLAG,
  TOKENOMICS_USAGE_LEDGER_FLAG,
} from '../../utils/feature-flags.js';

vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));

function makeAgent(): Agent {
  return {
    id: 'agent-usage-1',
    name: 'claude-worker',
    projectId: 'proj-1',
    template: 'default',
    phase: 'running',
    created: '2026-11-25T00:00:00Z',
    updated: '2026-11-25T00:00:00Z',
    messageMode: 'project',
    _capabilities: { actions: ['read'] },
  } as Agent;
}

describe('agent detail Usage tab experiment gate', () => {
  let container: HTMLElement;
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeAll(async () => {
    await import('./agent-detail.js');
  }, 30_000);

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    fetchMock = vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          agent_id: 'agent-usage-1',
          project_id: 'proj-1',
          window: { since: '2026-10-26T00:00:00Z', until: '2026-11-25T18:00:00Z' },
          calls: 0,
          error_calls: 0,
          events: 0,
          null_token_events: 0,
          tokens: {
            input: null,
            output: null,
            cache_read: null,
            cache_write: null,
            cache_write_1h: null,
            reasoning: null,
            summable_tokens: null,
          },
          by_model: [],
          measurement_status: 'unmeasured',
          as_of: '2026-11-25T18:00:00Z',
          last_receipt_at: null,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    vi.stubGlobal('fetch', fetchMock);
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    setFeatureFlag(AGENT_SECRETS_FLAG, false);
  });

  afterEach(() => {
    container.remove();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  async function mountWithLoadedAgent(): Promise<ScionPageAgentDetail> {
    const el = document.createElement('scion-page-agent-detail') as ScionPageAgentDetail;
    el.agentId = 'agent-usage-1';
    // Prevent connectedCallback's network load from overwriting test agent state.
    vi.spyOn(el as unknown as { loadData: () => Promise<void> }, 'loadData').mockResolvedValue();
    container.appendChild(el);
    const priv = el as unknown as { loading: boolean; agent: Agent | null };
    priv.loading = false;
    priv.agent = makeAgent();
    await el.updateComplete;
    return el;
  }

  it('hides Usage tab and panel when tokenomics.usage_ledger is off', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, false);
    const el = await mountWithLoadedAgent();

    expect(el.shadowRoot!.querySelector('[data-testid="agent-usage-tab"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="agent-usage-panel"]')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('renders Usage tab and lazy-loads scion-agent-usage-panel on first tab show when tokenomics.usage_ledger is on', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    const el = await mountWithLoadedAgent();

    const tab = el.shadowRoot!.querySelector('[data-testid="agent-usage-tab"]');
    const panel = el.shadowRoot!.querySelector('[data-testid="agent-usage-panel"]');
    expect(tab?.textContent?.trim()).toBe('Usage');
    expect(panel).not.toBeNull();
    expect(panel?.querySelector('scion-agent-usage-panel')?.getAttribute('agentId')).toBe(
      'agent-usage-1'
    );

    // Lazy load (N3): no fetch while Usage tab has not been shown yet.
    expect(fetchMock).not.toHaveBeenCalled();

    const tabGroup = el.shadowRoot!.querySelector('sl-tab-group');
    tabGroup?.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'usage' }, bubbles: true, composed: true })
    );
    await new Promise((r) => setTimeout(r, 0));

    expect(fetchMock).toHaveBeenCalledWith(
      '/api/v1/agents/agent-usage-1/usage?since=30d',
      expect.any(Object)
    );
  });

  it('retries failed lazy usage fetch when leaving and re-entering the Usage tab', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);

    fetchMock
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ error: { message: 'usage backend down' } }), {
          status: 503,
          headers: { 'Content-Type': 'application/json' },
        })
      )
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            agent_id: 'agent-usage-1',
            project_id: 'proj-1',
            window: { since: '2026-10-26T00:00:00Z', until: '2026-11-25T18:00:00Z' },
            calls: 1,
            error_calls: 0,
            events: 1,
            null_token_events: 0,
            tokens: {
              input: 100,
              output: 20,
              cache_read: 80,
              cache_write: 0,
              cache_write_1h: null,
              reasoning: null,
              summable_tokens: 200,
            },
            by_model: [],
            measurement_status: 'measured',
            as_of: '2026-11-25T18:00:00Z',
            last_receipt_at: '2026-11-25T17:59:00Z',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );

    const el = await mountWithLoadedAgent();
    const tabGroup = el.shadowRoot!.querySelector('sl-tab-group');
    const usagePanel = el.shadowRoot!.querySelector('scion-agent-usage-panel') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };

    // First entry into Usage tab fails -> error banner shown.
    tabGroup?.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'usage' }, bubbles: true, composed: true })
    );
    await new Promise((r) => setTimeout(r, 10));
    await usagePanel.updateComplete;

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(usagePanel.shadowRoot!.querySelector('[data-testid="usage-error"]')).not.toBeNull();

    // Switch away to Status tab, then re-enter Usage tab -> retries and recovers.
    tabGroup?.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'status' }, bubbles: true, composed: true })
    );
    tabGroup?.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'usage' }, bubbles: true, composed: true })
    );
    await new Promise((r) => setTimeout(r, 10));
    await usagePanel.updateComplete;

    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(usagePanel.shadowRoot!.querySelector('[data-testid="usage-error"]')).toBeNull();
    expect(
      usagePanel
        .shadowRoot!.querySelector('[data-testid="usage-summable-total"]')
        ?.textContent?.trim()
    ).toBe('200');
  });

  it('fetches agent usage budgets and renders pending stop_and_pause intervention with hidden-rule redaction', async () => {
    setFeatureFlag(TOKENOMICS_USAGE_LEDGER_FLAG, true);
    setFeatureFlag(TOKENOMICS_TOKEN_BUDGETS_FLAG, true);
    setFeatureFlag(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG, true);

    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request): Promise<Response> => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        if (url === '/api/v1/agents/agent-usage-1/usage/budgets') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                scope: { kind: 'agent', id: 'agent-usage-1' },
                as_of: '2026-12-29T18:00:15Z',
                budgets: [
                  {
                    id: 'b-agent-week',
                    limit_definition_id: 'def-agent-week',
                    limit_name: 'llm_units_per_agent_week',
                    unit: 'quota_millis',
                    scope_kind: 'agent',
                    scope_id: 'agent-usage-1',
                    window_start_utc: '2026-12-28T00:00:00Z',
                    window_end_utc: '2027-01-04T00:00:00Z',
                    cap: 50_000,
                    cap_exact: '50000',
                    token_action: 'stop_and_pause',
                    consumed: 50_000,
                    consumed_exact: '50000',
                    can_block: true,
                    state: 'exhausted',
                    thresholds_notified: 7,
                    override_until: null,
                    state_version: 2,
                    as_of: '2026-12-29T18:00:15Z',
                  },
                ],
                interventions: [
                  {
                    id: 'iv-1',
                    run_id: 'run-1',
                    generation: 1,
                    action: 'stop_and_pause',
                    status: 'pending',
                    due_at: '2026-12-29T18:00:45Z',
                    noticed_action: 'stop_and_pause',
                    notice_sent_at: '2026-12-29T18:00:15Z',
                    attempt_count: 0,
                    reason: '',
                    updated_at: '2026-12-29T18:00:15Z',
                    rules: [
                      {
                        limit_def_id: 'def-agent-week',
                        limit_name: 'llm_units_per_agent_week',
                        scope_kind: 'agent',
                        scope_id: 'agent-usage-1',
                        window_start_utc: '2026-12-28T00:00:00Z',
                        action: 'stop_and_pause',
                      },
                    ],
                    has_hidden_rules: true,
                    hidden_rule_count: 1,
                  },
                ],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agent_id: 'agent-usage-1',
              project_id: 'proj-1',
              window: { since: '2026-10-26T00:00:00Z', until: '2026-11-25T18:00:00Z' },
              calls: 0,
              error_calls: 0,
              events: 0,
              null_token_events: 0,
              tokens: {
                input: null,
                output: null,
                cache_read: null,
                cache_write: null,
                cache_write_1h: null,
                reasoning: null,
                summable_tokens: null,
              },
              by_model: [],
              measurement_status: 'unmeasured',
              as_of: '2026-12-29T18:00:15Z',
              last_receipt_at: null,
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = await mountWithLoadedAgent();
    const tabGroup = el.shadowRoot!.querySelector('sl-tab-group');
    tabGroup?.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'usage' }, bubbles: true, composed: true })
    );

    await vi.waitFor(() => {
      const budgetsPanel = el.shadowRoot!.querySelector(
        '[data-testid="agent-quotas-section"] scion-token-budgets-panel'
      ) as (HTMLElement & { updateComplete: Promise<boolean> }) | null;
      expect(
        budgetsPanel?.shadowRoot?.querySelector('[data-testid="quota-interventions-section"]')
      ).not.toBeNull();
    });

    const budgetsPanel = el.shadowRoot!.querySelector(
      '[data-testid="agent-quotas-section"] scion-token-budgets-panel'
    ) as HTMLElement;
    expect(
      budgetsPanel.shadowRoot
        ?.querySelector('[data-testid="intervention-action-badge"]')
        ?.textContent?.trim()
    ).toBe('Stop & pause');
    expect(
      budgetsPanel.shadowRoot?.querySelector('[data-testid="intervention-due-at"]')?.textContent
    ).toContain('in 30s');
    expect(
      budgetsPanel.shadowRoot?.querySelector('[data-testid="intervention-hidden-rules"]')
        ?.textContent
    ).toContain('+ 1 additional hidden restriction');
  });
});
