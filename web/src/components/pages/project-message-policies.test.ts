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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { resetServerFlagStateForTests, setServerFlags } from '../../utils/feature-flags.js';
import './project-message-policies.js';
import type { ScionPageProjectMessagePolicies } from './project-message-policies.js';
import type { ScionMessagePolicyList } from '../message-policies/policy-list.js';
import type { ScionMessagePolicyOutcomes } from '../message-policies/policy-outcomes.js';
import './project-detail.js';
import type { ScionPageProjectDetail } from './project-detail.js';
import '../app-shell.js';
import type { ScionAppShell } from '../app-shell.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const SAMPLE_COVERAGE = {
  enforced_surfaces: ['agent_to_user', 'agent_to_conversation', 'agent_dm', 'mention_delivery'],
  uncovered_agent_paths: ['group_post', 'group_set', 'mention_fanout'],
};

const SAMPLE_POLICIES = [
  {
    id: 'pol-1',
    project_id: 'proj-1',
    name: 'no-prose-choices',
    description: 'Require structured choices',
    enabled: true,
    mode: 'enforce',
    scope: {
      surfaces: ['agent_to_user', 'agent_to_conversation'],
      sender: { all_agents: true },
      recipient: { kinds: ['user', 'conversation'] },
    },
    violation_rule: "!message.has_choices && message.body.contains('Option A')",
    on_failed: 'reject',
    reject_reason: 'Prose choices are not permitted.',
    reject_remediation: 'Use structured choices.',
    revision: 3,
    created_at: '2026-11-27T01:00:00Z',
    updated_at: '2026-11-27T02:00:00Z',
  },
  {
    id: 'pol-2',
    project_id: 'proj-1',
    name: 'topic-guard',
    description: 'Keep DMs on topic',
    enabled: true,
    mode: 'shadow',
    scope: {
      surfaces: ['agent_dm'],
      sender: { all_agents: true },
    },
    violation_rule: "judgment_labels.on_topic == 'out_of_scope'",
    system_one_rule: '{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1}}',
    system_one_refs: ['gemini-main'],
    on_uncertain: 'reject',
    on_failed: 'admit',
    on_failed_reasons: { timeout: 'admit' },
    revision: 1,
    created_at: '2026-11-26T01:00:00Z',
    updated_at: '2026-11-26T12:00:00Z',
  },
];

const SAMPLE_DECISIONS_PAGE_1 = [
  {
    id: 'dec-1',
    project_id: 'proj-1',
    policy_id: 'pol-1',
    policy_name: 'no-prose-choices',
    policy_revision: 3,
    mode: 'enforce',
    surface: 'agent_to_user',
    sender_kind: 'agent',
    sender_id: 'agent-1',
    recipient_kind: 'user',
    recipient_id: 'user-1',
    class: 'violation',
    action: 'rejected',
    reason: 'policy_rejected',
    elapsed_ms: 4,
    created_at: '2026-11-27T10:02:11Z',
  },
  {
    id: 'dec-2',
    project_id: 'proj-1',
    policy_id: 'pol-2',
    policy_name: 'topic-guard',
    policy_revision: 1,
    mode: 'shadow',
    surface: 'agent_dm',
    sender_kind: 'agent',
    sender_id: 'agent-1',
    recipient_kind: 'agent',
    recipient_id: 'agent-2',
    message_id: 'msg-admitted-99',
    class: 'pass',
    action: 'admitted',
    elapsed_ms: 120,
    created_at: '2026-11-27T09:58:40Z',
    evaluation: {
      eval_id: 'eval-200',
      class: 'pass',
      reason: 'in_scope',
      rule: {
        consumer: 'message_policy',
        rule_id: 'pol-2',
        revision: 1,
        dialect: 'system_one',
      },
      source_eval_id: 'eval-primary-0001',
      cache_hit: true,
      instance: 'gemini-main',
      configured_model: 'gemini-decision-1',
      resolved_model: 'gemini-decision-1',
      elapsed_ms: 118,
      usage: {
        input_tokens: 42,
        output_tokens: 8,
        total_tokens: 50,
        requests: 1,
      },
    },
  },
];

describe('scion-page-project-message-policies', () => {
  beforeEach(() => {
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    window.history.replaceState({}, '', '/projects/proj-1/message-policies');
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders 404 and makes zero API calls when hub.message_policies is off (even if hub.system_one is on)', async () => {
    setServerFlags({ 'hub.message_policies': false, 'hub.system_one': true });
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-page-404')).toBeTruthy();
    });

    expect(el.shadowRoot?.querySelector('sl-tab-group')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('renders policy list, verbatim coverage banner, and hides System One columns/fields when hub.system_one is off', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': false });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/message-policies/decisions')) {
          return Promise.resolve(
            jsonResponse({ decisions: SAMPLE_DECISIONS_PAGE_1, total_count: 2 })
          );
        }
        if (url.includes('/message-policies/pol-2')) {
          return Promise.resolve(
            jsonResponse({ ...SAMPLE_POLICIES[1], coverage: SAMPLE_COVERAGE })
          );
        }
        if (url.includes('/message-policies')) {
          return Promise.resolve(
            jsonResponse({
              policies: SAMPLE_POLICIES,
              coverage: SAMPLE_COVERAGE,
              total_count: 2,
            })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [{ id: 'agent-1', name: 'qa-1' }] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies', 'manage_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    let listEl: ScionMessagePolicyList | null = null;
    await vi.waitFor(() => {
      listEl = el.shadowRoot?.querySelector(
        'scion-message-policy-list'
      ) as ScionMessagePolicyList | null;
      expect(listEl?.shadowRoot?.querySelector('[data-policies-table]')).toBeTruthy();
    });

    // Coverage banner renders API values verbatim and contains no extra static claims or notes.
    const banner = listEl!.shadowRoot!.querySelector('[data-coverage-banner]')!;
    expect(banner.querySelector('[data-coverage-static]')).toBeNull();
    const enforcedChips = Array.from(
      banner.querySelectorAll('[data-coverage-enforced] [data-surface]')
    ).map((n) => n.textContent?.trim());
    expect(enforcedChips).toEqual(SAMPLE_COVERAGE.enforced_surfaces);

    const uncoveredChips = Array.from(
      banner.querySelectorAll('[data-coverage-uncovered] [data-uncovered]')
    ).map((n) => n.textContent?.trim());
    expect(uncoveredChips).toEqual(SAMPLE_COVERAGE.uncovered_agent_paths);

    const normalizedBannerText = banner.textContent?.replace(/\s+/g, ' ').trim();
    expect(normalizedBannerText).toBe(
      [
        'Coverage on this Hub',
        'Evaluated',
        SAMPLE_COVERAGE.enforced_surfaces.join(''),
        'NOT evaluated (agent)',
        SAMPLE_COVERAGE.uncovered_agent_paths.join(''),
      ].join(' ')
    );

    // hub.system_one off hides the Rule engines column and System One badges.
    expect(listEl!.shadowRoot!.querySelector('[data-col-engines]')).toBeNull();
    expect(listEl!.shadowRoot!.querySelector('[data-system-one-badge]')).toBeNull();

    // Open detail drawer for topic-guard -> System One section stays hidden while hub.system_one is off.
    const topicBtn = listEl!.shadowRoot!.querySelector(
      '[data-policy-name="topic-guard"]'
    ) as HTMLButtonElement;
    topicBtn.click();
    await vi.waitFor(() => {
      expect(listEl!.shadowRoot!.querySelector('[data-detail-legacy-chain-view]')).toBeTruthy();
    });
    expect(listEl!.shadowRoot!.querySelector('[data-detail-system-one-section]')).toBeNull();
  });

  it('shows System One column, badges, and detail fields when hub.system_one is on', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': true });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/message-policies/decisions')) {
          return Promise.resolve(jsonResponse({ decisions: [], total_count: 0 }));
        }
        if (url.includes('/message-policies/pol-2')) {
          return Promise.resolve(
            jsonResponse({ ...SAMPLE_POLICIES[1], coverage: SAMPLE_COVERAGE })
          );
        }
        if (url.includes('/message-policies')) {
          return Promise.resolve(
            jsonResponse({
              policies: SAMPLE_POLICIES,
              coverage: SAMPLE_COVERAGE,
              total_count: 2,
            })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies', 'manage_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    let listEl: ScionMessagePolicyList | null = null;
    await vi.waitFor(() => {
      listEl = el.shadowRoot?.querySelector(
        'scion-message-policy-list'
      ) as ScionMessagePolicyList | null;
      expect(listEl?.shadowRoot?.querySelector('[data-col-engines]')).toBeTruthy();
    });

    expect(listEl!.shadowRoot!.querySelector('[data-system-one-badge]')).toBeTruthy();

    const topicBtn = listEl!.shadowRoot!.querySelector(
      '[data-policy-name="topic-guard"]'
    ) as HTMLButtonElement;
    topicBtn.click();
    await vi.waitFor(() => {
      expect(listEl!.shadowRoot!.querySelector('[data-detail-system-one-section]')).toBeTruthy();
    });
    expect(
      listEl!.shadowRoot!.querySelector('[data-detail-system-one-rule]')?.textContent
    ).toContain('system_one');
  });

  it('shows read-only indicator for viewer capability, makes zero /decisions calls, hides Outcomes tab and drawer link, and renders no edit controls (R1)', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': false });

    const requestedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        requestedUrls.push(url);
        if (url.includes('/message-policies/decisions')) {
          return Promise.resolve(jsonResponse({ error: { message: 'Forbidden' } }, 403));
        }
        if (url.includes('/message-policies/pol-1')) {
          return Promise.resolve(
            jsonResponse({ ...SAMPLE_POLICIES[0], coverage: SAMPLE_COVERAGE })
          );
        }
        if (url.includes('/message-policies')) {
          return Promise.resolve(
            jsonResponse({
              policies: SAMPLE_POLICIES,
              coverage: SAMPLE_COVERAGE,
              total_count: 2,
            })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    let listEl: ScionMessagePolicyList | null = null;
    await vi.waitFor(() => {
      listEl = el.shadowRoot?.querySelector(
        'scion-message-policy-list'
      ) as ScionMessagePolicyList | null;
      expect(listEl?.shadowRoot?.querySelector('[data-readonly-indicator]')).toBeTruthy();
    });

    expect(el.shadowRoot?.querySelector('[data-tab-outcomes]')).toBeNull();
    expect(el.shadowRoot?.querySelector('scion-message-policy-outcomes')).toBeNull();
    expect(requestedUrls.some((u) => u.includes('/decisions'))).toBe(false);
    expect(listEl!.shadowRoot!.textContent).not.toContain('New policy');
    expect(listEl!.shadowRoot!.textContent).not.toContain('Delete');

    // Open policy detail drawer -> "View policy outcomes" button must be absent for read-only callers.
    const polBtn = listEl!.shadowRoot!.querySelector(
      '[data-policy-name="no-prose-choices"]'
    ) as HTMLButtonElement;
    polBtn.click();
    await vi.waitFor(() => {
      expect(listEl!.shadowRoot!.querySelector('[data-detail-legacy-chain-view]')).toBeTruthy();
    });
    expect(listEl!.shadowRoot!.querySelector('[data-view-policy-outcomes]')).toBeNull();
  });

  it('blocks access when project capabilities lack read_message_policies', async () => {
    setServerFlags({ 'hub.message_policies': true });
    const fetchMock = vi.fn().mockImplementation(() =>
      Promise.resolve(
        jsonResponse({
          id: 'proj-1',
          name: 'Billing',
          _capabilities: { actions: ['read'] },
        })
      )
    );
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-page-forbidden]')).toBeTruthy();
    });

    // Only the project fetch ran; no message-policies endpoints were called.
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it('handles empty policy list (still showing coverage banner) and API errors', async () => {
    setServerFlags({ 'hub.message_policies': true });

    let failPolicies = false;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/message-policies/decisions')) {
          return Promise.resolve(jsonResponse({ decisions: [], total_count: 0 }));
        }
        if (url.includes('/message-policies')) {
          if (failPolicies) {
            return Promise.resolve(jsonResponse({ error: { message: 'Backend timeout' } }, 500));
          }
          return Promise.resolve(
            jsonResponse({ policies: [], coverage: SAMPLE_COVERAGE, total_count: 0 })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    let listEl: ScionMessagePolicyList | null = null;
    await vi.waitFor(() => {
      listEl = el.shadowRoot?.querySelector(
        'scion-message-policy-list'
      ) as ScionMessagePolicyList | null;
      expect(listEl?.shadowRoot?.querySelector('[data-policies-empty]')).toBeTruthy();
    });
    expect(listEl!.shadowRoot!.querySelector('[data-coverage-banner]')).toBeTruthy();

    failPolicies = true;
    await listEl!.loadPolicies();
    await listEl!.updateComplete;
    const errEl = listEl!.shadowRoot!.querySelector('[data-policies-error]');
    expect(errEl?.textContent).toContain('Backend timeout');
  });

  it('supports Policy outcomes filtering, cursor paging, rejected no-message-link, and content-free evaluation drawer', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': true });
    window.history.replaceState({}, '', '/projects/proj-1/message-policies?tab=outcomes');

    const requestedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        requestedUrls.push(url);
        if (url.includes('/message-policies/decisions')) {
          if (url.includes('cursor=cur-page-2')) {
            return Promise.resolve(
              jsonResponse({
                decisions: [
                  {
                    ...SAMPLE_DECISIONS_PAGE_1[0],
                    id: 'dec-3',
                  },
                ],
                total_count: 3,
              })
            );
          }
          return Promise.resolve(
            jsonResponse({
              decisions: SAMPLE_DECISIONS_PAGE_1,
              next_cursor: 'cur-page-2',
              total_count: 3,
            })
          );
        }
        if (url.includes('/message-policies')) {
          return Promise.resolve(
            jsonResponse({
              policies: SAMPLE_POLICIES,
              coverage: SAMPLE_COVERAGE,
              total_count: 2,
            })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(
            jsonResponse({
              agents: [
                { id: 'agent-1', name: 'qa-1' },
                { id: 'agent-2', name: 'db-1' },
              ],
            })
          );
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies', 'manage_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    let outcomesEl: ScionMessagePolicyOutcomes | null = null;
    await vi.waitFor(() => {
      outcomesEl = el.shadowRoot?.querySelector(
        'scion-message-policy-outcomes'
      ) as ScionMessagePolicyOutcomes | null;
      expect(outcomesEl?.shadowRoot?.querySelector('[data-outcomes-table]')).toBeTruthy();
    });

    // Rejected row (dec-1) carries NO message ref; admitted row (dec-2) shows msg ref.
    const rejectedRow = outcomesEl!.shadowRoot!.querySelector('[data-outcome-row="dec-1"]');
    expect(rejectedRow?.querySelector('[data-outcome-message-ref]')).toBeNull();
    const admittedRow = outcomesEl!.shadowRoot!.querySelector('[data-outcome-row="dec-2"]');
    expect(admittedRow?.querySelector('[data-outcome-message-ref="msg-admitted-99"]')).toBeTruthy();

    // Open row drawer on dec-2 -> renders content-free evaluation projection.
    const openBtn = outcomesEl!.shadowRoot!.querySelector(
      '[data-outcome-open="dec-2"]'
    ) as HTMLButtonElement;
    openBtn.click();
    await outcomesEl!.updateComplete;
    const proj = outcomesEl!.shadowRoot!.querySelector('[data-evaluation-projection]');
    expect(proj).toBeTruthy();
    expect(proj?.querySelector('[data-eval-rule-ref]')?.textContent).toContain('pol-2');
    expect(proj?.querySelector('[data-eval-source-id]')?.textContent?.trim()).toBe(
      'eval-primary-0001'
    );
    expect(proj?.querySelector('[data-eval-usage]')?.textContent).toContain('50');

    // Cursor paging: click Next -> sends cursor=cur-page-2, then renders page 2.
    const nextBtn = outcomesEl!.shadowRoot!.querySelector('[data-outcomes-next]') as HTMLElement;
    nextBtn.click();
    await vi.waitFor(() => {
      expect(
        requestedUrls.some(
          (u) => u.includes('/message-policies/decisions') && u.includes('cursor=cur-page-2')
        )
      ).toBe(true);
      expect(outcomesEl!.shadowRoot!.querySelector('[data-outcome-row="dec-3"]')).toBeTruthy();
    });

    // Apply mode filter -> resets cursor and passes mode=enforce.
    const modeSel = outcomesEl!.shadowRoot!.querySelector(
      '[data-outcome-filter-mode]'
    ) as HTMLSelectElement;
    modeSel.value = 'enforce';
    modeSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await vi.waitFor(() => {
      expect(
        requestedUrls.some(
          (u) =>
            u.includes('/message-policies/decisions') &&
            u.includes('mode=enforce') &&
            !u.includes('cursor=')
        )
      ).toBe(true);
    });
  });

  it('shows the Message Policies link on project-detail only when flag is on AND caller can read', async () => {
    window.history.replaceState({}, '', '/projects/proj-1');
    class MockEventSource {
      addEventListener(): void {}
      removeEventListener(): void {}
      close(): void {}
    }
    vi.stubGlobal('EventSource', MockEventSource);

    let projectCaps = { actions: ['read'] };
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [], totalCount: 0 }));
        }
        return Promise.resolve(
          jsonResponse({ id: 'proj-1', name: 'Alpha Project', _capabilities: projectCaps })
        );
      })
    );

    // Flag OFF + read capability -> hidden.
    projectCaps = { actions: ['read', 'read_message_policies'] };
    setServerFlags({ 'hub.message_policies': false });
    const detail = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    document.body.appendChild(detail);
    await vi.waitFor(() => {
      expect(detail.shadowRoot?.textContent).toContain('Alpha Project');
    });
    expect(detail.shadowRoot?.querySelector('[data-message-policies-button]')).toBeNull();

    // Flag ON + read capability -> visible in project sidebar nav (not header).
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    setServerFlags({ 'hub.message_policies': true });
    await detail.updateComplete;
    expect(detail.shadowRoot?.querySelector('[data-message-policies-button]')).toBeNull();

    await import('../shared/nav.js');
    const nav = document.createElement('scion-nav');
    nav.currentPath = '/projects/proj-1';
    document.body.appendChild(nav);
    await vi.waitFor(() => {
      expect(
        nav.shadowRoot?.querySelector('a.nav-link[href="/projects/proj-1/message-policies"]')
      ).not.toBeNull();
    });
    const link = nav.shadowRoot?.querySelector(
      'a.nav-link[href="/projects/proj-1/message-policies"]'
    ) as HTMLAnchorElement | null;
    expect(link?.getAttribute('href')).toBe('/projects/proj-1/message-policies');
    nav.remove();

    // Flag ON + NO read_message_policies capability -> hidden in both header and sidebar.
    detail.remove();
    const { resetProjectNavContextForTests } = await import('../../client/project-nav-context.js');
    resetProjectNavContextForTests();
    projectCaps = { actions: ['read'] };
    const detailNoPerm = document.createElement(
      'scion-page-project-detail'
    ) as ScionPageProjectDetail;
    document.body.appendChild(detailNoPerm);
    await vi.waitFor(() => {
      expect(detailNoPerm.shadowRoot?.textContent).toContain('Alpha Project');
    });
    expect(detailNoPerm.shadowRoot?.querySelector('[data-message-policies-button]')).toBeNull();

    const navNoPerm = document.createElement('scion-nav');
    navNoPerm.currentPath = '/projects/proj-1';
    document.body.appendChild(navNoPerm);
    await navNoPerm.updateComplete;
    expect(
      navNoPerm.shadowRoot?.querySelector('a.nav-link[href="/projects/proj-1/message-policies"]')
    ).toBeNull();
    navNoPerm.remove();
  });

  it('resolves app-shell page title to Message Policies only when hub.message_policies is on', async () => {
    const shell = document.createElement('scion-app') as ScionAppShell;
    shell.currentPath = '/projects/proj-1/message-policies';

    setServerFlags({ 'hub.message_policies': false });
    document.body.appendChild(shell);
    await shell.updateComplete;
    expect((shell as unknown as { getPageTitle(): string }).getPageTitle()).toBe('Page Not Found');

    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    setServerFlags({ 'hub.message_policies': true });
    expect((shell as unknown as { getPageTitle(): string }).getPageTitle()).toBe(
      'Message Policies'
    );
  });

  it('renders mutated coverage fixture verbatim with one enforced surface and empty uncovered list (R1)', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': false });
    const mutatedCoverage = {
      enforced_surfaces: ['agent_to_user'],
      uncovered_agent_paths: [] as string[],
    };

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/message-policies/decisions')) {
          return Promise.resolve(jsonResponse({ decisions: [], total_count: 0 }));
        }
        if (url.includes('/message-policies')) {
          return Promise.resolve(
            jsonResponse({ policies: [], coverage: mutatedCoverage, total_count: 0 })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    let listEl: ScionMessagePolicyList | null = null;
    await vi.waitFor(() => {
      listEl = el.shadowRoot?.querySelector(
        'scion-message-policy-list'
      ) as ScionMessagePolicyList | null;
      expect(listEl?.shadowRoot?.querySelector('[data-coverage-banner]')).toBeTruthy();
    });

    const banner = listEl!.shadowRoot!.querySelector('[data-coverage-banner]')!;
    expect(banner.textContent?.replace(/\s+/g, ' ').trim()).toBe(
      'Coverage on this Hub Evaluated agent_to_user NOT evaluated (agent) None'
    );
  });

  it('ignores stale out-of-order responses in loadDecisions and loadPolicies (O1)', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': false });
    window.history.replaceState({}, '', '/projects/proj-1/message-policies?tab=outcomes');

    let resolveFirstDecisions!: (res: Response) => void;
    let resolveSecondDecisions!: (res: Response) => void;
    let decisionCall = 0;

    let resolveFirstPolicies!: (res: Response) => void;
    let resolveSecondPolicies!: (res: Response) => void;
    let policyCall = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/message-policies/decisions')) {
          decisionCall += 1;
          if (decisionCall === 1) {
            return new Promise<Response>((resolve) => {
              resolveFirstDecisions = resolve;
            });
          }
          return new Promise<Response>((resolve) => {
            resolveSecondDecisions = resolve;
          });
        }
        if (url.includes('/message-policies') && url.includes('limit=200')) {
          return Promise.resolve(
            jsonResponse({ policies: SAMPLE_POLICIES, coverage: SAMPLE_COVERAGE, total_count: 2 })
          );
        }
        if (url.includes('/message-policies')) {
          policyCall += 1;
          if (policyCall === 1) {
            return new Promise<Response>((resolve) => {
              resolveFirstPolicies = resolve;
            });
          }
          return new Promise<Response>((resolve) => {
            resolveSecondPolicies = resolve;
          });
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies', 'manage_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    let outcomesEl: ScionMessagePolicyOutcomes | null = null;
    let listEl: ScionMessagePolicyList | null = null;
    await vi.waitFor(() => {
      outcomesEl = el.shadowRoot?.querySelector(
        'scion-message-policy-outcomes'
      ) as ScionMessagePolicyOutcomes | null;
      listEl = el.shadowRoot?.querySelector(
        'scion-message-policy-list'
      ) as ScionMessagePolicyList | null;
      expect(decisionCall).toBe(1);
      expect(policyCall).toBe(1);
    });

    // Trigger second requests before first requests resolve.
    const modeSel = outcomesEl!.shadowRoot!.querySelector(
      '[data-outcome-filter-mode]'
    ) as HTMLSelectElement;
    modeSel.value = 'enforce';
    modeSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));

    const policyModeSel = listEl!.shadowRoot!.querySelector(
      '[data-filter-mode]'
    ) as HTMLSelectElement;
    policyModeSel.value = 'enforce';
    policyModeSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));

    await vi.waitFor(() => {
      expect(decisionCall).toBe(2);
      expect(policyCall).toBe(2);
    });

    // Resolve SECOND (newer) responses first.
    resolveSecondDecisions(
      jsonResponse({
        decisions: [{ ...SAMPLE_DECISIONS_PAGE_1[0], id: 'dec-newer' }],
        total_count: 1,
      })
    );
    resolveSecondPolicies(
      jsonResponse({
        policies: [{ ...SAMPLE_POLICIES[0], id: 'pol-newer', name: 'newer-policy' }],
        coverage: SAMPLE_COVERAGE,
        total_count: 1,
      })
    );

    await vi.waitFor(() => {
      expect(outcomesEl!.shadowRoot!.querySelector('[data-outcome-row="dec-newer"]')).toBeTruthy();
      expect(listEl!.shadowRoot!.querySelector('[data-policy-row="pol-newer"]')).toBeTruthy();
    });

    // Now resolve FIRST (stale) responses -> must be ignored.
    resolveFirstDecisions(
      jsonResponse({
        decisions: [{ ...SAMPLE_DECISIONS_PAGE_1[0], id: 'dec-stale' }],
        total_count: 1,
      })
    );
    resolveFirstPolicies(
      jsonResponse({
        policies: [{ ...SAMPLE_POLICIES[0], id: 'pol-stale', name: 'stale-policy' }],
        coverage: SAMPLE_COVERAGE,
        total_count: 1,
      })
    );

    await new Promise((r) => setTimeout(r, 20));
    await outcomesEl!.updateComplete;
    await listEl!.updateComplete;

    expect(outcomesEl!.shadowRoot!.querySelector('[data-outcome-row="dec-newer"]')).toBeTruthy();
    expect(outcomesEl!.shadowRoot!.querySelector('[data-outcome-row="dec-stale"]')).toBeNull();
    expect(listEl!.shadowRoot!.querySelector('[data-policy-row="pol-newer"]')).toBeTruthy();
    expect(listEl!.shadowRoot!.querySelector('[data-policy-row="pol-stale"]')).toBeNull();
  });

  it('retains active policyFilter option, shows shadow action verbatim, hides System One drawer when off, suppresses message_id on rejected rows, and never renders extra disclosure keys (O2/O3/O4)', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': false });
    window.history.replaceState(
      {},
      '',
      '/projects/proj-1/message-policies?tab=outcomes&policy=pol-deleted-999'
    );

    const decisionsFixture = [
      {
        ...SAMPLE_DECISIONS_PAGE_1[0],
        id: 'dec-rej-with-msg',
        action: 'rejected',
        message_id: 'msg-should-never-render',
      },
      {
        ...SAMPLE_DECISIONS_PAGE_1[1],
        id: 'dec-shadow-viol',
        mode: 'shadow',
        class: 'violation',
        action: 'shadow',
        evaluation: {
          ...SAMPLE_DECISIONS_PAGE_1[1].evaluation,
          body: 'SECRET_BODY_TEXT',
          prompt: 'SECRET_PROMPT_TEXT',
          copy_facts: { leak: 'SECRET_COPY_FACT' },
          answers: {
            on_topic: {
              question_id: 'on_topic',
              primitive: 'choice',
              status: 'answered',
              required: true,
              choice: 'out_of_scope',
              notes: ['SECRET_NOTE_TEXT'],
            },
          },
        },
      },
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/message-policies/decisions')) {
          return Promise.resolve(jsonResponse({ decisions: decisionsFixture, total_count: 2 }));
        }
        if (url.includes('/message-policies')) {
          return Promise.resolve(
            jsonResponse({
              policies: SAMPLE_POLICIES,
              coverage: SAMPLE_COVERAGE,
              total_count: 2,
            })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies', 'manage_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    let outcomesEl: ScionMessagePolicyOutcomes | null = null;
    await vi.waitFor(() => {
      outcomesEl = el.shadowRoot?.querySelector(
        'scion-message-policy-outcomes'
      ) as ScionMessagePolicyOutcomes | null;
      expect(outcomesEl?.shadowRoot?.querySelector('[data-outcomes-table]')).toBeTruthy();
    });

    // O2: deep-linked policy ID not in current policies list still has a selectable option.
    expect(
      outcomesEl!.shadowRoot!.querySelector(
        '[data-outcome-filter-policy] sl-option[value="pol-deleted-999"][data-active-policy-fallback]'
      )
    ).toBeTruthy();

    // O4: rejected decision WITH a message_id fixture renders NO message link in row or drawer.
    const rejRow = outcomesEl!.shadowRoot!.querySelector('[data-outcome-row="dec-rej-with-msg"]')!;
    expect(rejRow.querySelector('[data-outcome-message-ref]')).toBeNull();
    (rejRow.querySelector('[data-outcome-open="dec-rej-with-msg"]') as HTMLButtonElement).click();
    await outcomesEl!.updateComplete;
    expect(outcomesEl!.shadowRoot!.querySelector('[data-drawer-message-id]')).toBeNull();

    // O3: shadow row with class=violation renders action verbatim ("shadow"), not "would reject".
    const shadowRow = outcomesEl!.shadowRoot!.querySelector(
      '[data-outcome-row="dec-shadow-viol"]'
    )!;
    expect(shadowRow.textContent).not.toContain('would reject');
    expect(shadowRow.textContent).toContain('shadow');

    // O4: opening outcome drawer with hub.system_one OFF hides the System One projection section.
    (shadowRow.querySelector('[data-outcome-open="dec-shadow-viol"]') as HTMLButtonElement).click();
    await outcomesEl!.updateComplete;
    expect(outcomesEl!.shadowRoot!.querySelector('[data-evaluation-projection]')).toBeNull();

    // O4 disclosure regression: flip hub.system_one ON -> projection renders, but extra/unknown
    // keys (body, prompt, copy_facts, answers[*].notes) are NEVER rendered.
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': true });
    await el.updateComplete;
    await outcomesEl!.updateComplete;

    const drawer = outcomesEl!.shadowRoot!.querySelector('[data-outcome-drawer]')!;
    expect(drawer.querySelector('[data-evaluation-projection]')).toBeTruthy();
    expect(drawer.textContent).not.toContain('SECRET_BODY_TEXT');
    expect(drawer.textContent).not.toContain('SECRET_PROMPT_TEXT');
    expect(drawer.textContent).not.toContain('SECRET_COPY_FACT');
    expect(drawer.textContent).not.toContain('SECRET_NOTE_TEXT');
  });

  it('shows manage-required notice and makes zero /decisions calls when read-only caller deep-links ?tab=outcomes (R1)', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': false });
    window.history.replaceState({}, '', '/projects/proj-1/message-policies?tab=outcomes');

    const requestedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        requestedUrls.push(url);
        if (url.includes('/message-policies/decisions')) {
          return Promise.resolve(jsonResponse({ error: { message: 'Forbidden' } }, 403));
        }
        if (url.includes('/message-policies')) {
          return Promise.resolve(
            jsonResponse({
              policies: SAMPLE_POLICIES,
              coverage: SAMPLE_COVERAGE,
              total_count: 2,
            })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-outcomes-manage-required]')).toBeTruthy();
    });

    const notice = el.shadowRoot!.querySelector('[data-outcomes-manage-required]')!;
    expect(notice.textContent).toContain('project.manage_message_policies');
    expect(el.shadowRoot?.querySelector('[data-tab-outcomes]')).toBeNull();
    expect(el.shadowRoot?.querySelector('scion-message-policy-outcomes')).toBeNull();
    expect(requestedUrls.some((u) => u.includes('/decisions'))).toBe(false);
  });

  it('paginates all policies into the Outcomes Policy filter dropdown without truncating at 50 (O1)', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': false });
    window.history.replaceState({}, '', '/projects/proj-1/message-policies?tab=outcomes');

    const pol51 = {
      ...SAMPLE_POLICIES[0],
      id: 'pol-51',
      name: 'policy-51',
    };

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/message-policies/decisions')) {
          return Promise.resolve(jsonResponse({ decisions: [], total_count: 0 }));
        }
        if (url.includes('/message-policies') && url.includes('limit=200')) {
          if (url.includes('cursor=all-p2')) {
            return Promise.resolve(
              jsonResponse({ policies: [pol51], coverage: SAMPLE_COVERAGE, total_count: 51 })
            );
          }
          return Promise.resolve(
            jsonResponse({
              policies: SAMPLE_POLICIES,
              coverage: SAMPLE_COVERAGE,
              next_cursor: 'all-p2',
              total_count: 51,
            })
          );
        }
        if (url.includes('/message-policies')) {
          return Promise.resolve(
            jsonResponse({
              policies: SAMPLE_POLICIES,
              coverage: SAMPLE_COVERAGE,
              next_cursor: 'list-p2',
              total_count: 51,
            })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies', 'manage_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const outcomesEl = el.shadowRoot?.querySelector(
        'scion-message-policy-outcomes'
      ) as ScionMessagePolicyOutcomes | null;
      expect(
        outcomesEl?.shadowRoot?.querySelector(
          '[data-outcome-filter-policy] sl-option[value="pol-51"]'
        )
      ).toBeTruthy();
    });
  });

  it('supports policy list Prev/Next cursor paging and resets cursor on filter change (O2)', async () => {
    setServerFlags({ 'hub.message_policies': true, 'hub.system_one': false });

    const listRequests: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/message-policies') && !url.includes('/decisions')) {
          listRequests.push(url);
          if (url.includes('cursor=pol-cur-2')) {
            return Promise.resolve(
              jsonResponse({
                policies: [{ ...SAMPLE_POLICIES[1], id: 'pol-page-2', name: 'page-2-policy' }],
                coverage: SAMPLE_COVERAGE,
                total_count: 3,
              })
            );
          }
          return Promise.resolve(
            jsonResponse({
              policies: [SAMPLE_POLICIES[0]],
              coverage: SAMPLE_COVERAGE,
              next_cursor: 'pol-cur-2',
              total_count: 3,
            })
          );
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Billing',
            _capabilities: { actions: ['read_message_policies'] },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-page-project-message-policies'
    ) as ScionPageProjectMessagePolicies;
    document.body.appendChild(el);

    let listEl: ScionMessagePolicyList | null = null;
    await vi.waitFor(() => {
      listEl = el.shadowRoot?.querySelector(
        'scion-message-policy-list'
      ) as ScionMessagePolicyList | null;
      expect(listEl?.shadowRoot?.querySelector('[data-policy-row="pol-1"]')).toBeTruthy();
    });

    // Click Next -> requests cursor=pol-cur-2 and renders page 2.
    (listEl!.shadowRoot!.querySelector('[data-next-page]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(listEl!.shadowRoot!.querySelector('[data-policy-row="pol-page-2"]')).toBeTruthy();
    });
    expect(listRequests.at(-1)).toContain('cursor=pol-cur-2');

    // Click Previous -> requests page 0 with no cursor param and renders page 1.
    (listEl!.shadowRoot!.querySelector('[data-prev-page]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(listEl!.shadowRoot!.querySelector('[data-policy-row="pol-1"]')).toBeTruthy();
    });
    expect(listRequests.at(-1)).not.toContain('cursor=');

    // Navigate to page 2 again, then change mode filter -> resets cursor and passes mode=enforce.
    (listEl!.shadowRoot!.querySelector('[data-next-page]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(listEl!.shadowRoot!.querySelector('[data-policy-row="pol-page-2"]')).toBeTruthy();
    });

    const modeSel = listEl!.shadowRoot!.querySelector('[data-filter-mode]') as HTMLSelectElement;
    modeSel.value = 'enforce';
    modeSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await vi.waitFor(() => {
      expect(listRequests.at(-1)).toContain('mode=enforce');
    });
    expect(listRequests.at(-1)).not.toContain('cursor=');
  });

  it('Observations manual Refresh re-fetches with active filters, disables button during loading (preventing duplicates), and shows failure state', async () => {
    const decisionUrls: string[] = [];
    let pendingResolve: ((res: Response) => void) | null = null;
    let callCount = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (!url.includes('/message-policies/decisions')) {
          return Promise.resolve(jsonResponse({}));
        }
        decisionUrls.push(url);
        callCount += 1;
        if (callCount === 1) {
          return Promise.resolve(
            jsonResponse({
              decisions: [
                {
                  id: 'dec-initial',
                  policy_id: 'pol-1',
                  policy_name: 'Policy One',
                  policy_revision: 1,
                  mode: 'enforce',
                  surface: 'agent_to_user',
                  sender_kind: 'agent',
                  sender_id: 'a1',
                  recipient_kind: 'user',
                  recipient_id: 'u1',
                  class: 'violation',
                  action: 'rejected',
                  elapsed_ms: 5,
                  created_at: '2026-12-01T21:00:00Z',
                },
              ],
              total_count: 1,
            })
          );
        }
        if (callCount === 2) {
          // Mode filter change
          return Promise.resolve(
            jsonResponse({
              decisions: [
                {
                  id: 'dec-filtered',
                  policy_id: 'pol-1',
                  policy_name: 'Policy One',
                  policy_revision: 1,
                  mode: 'enforce',
                  surface: 'agent_to_user',
                  sender_kind: 'agent',
                  sender_id: 'a1',
                  recipient_kind: 'user',
                  recipient_id: 'u1',
                  class: 'violation',
                  action: 'rejected',
                  elapsed_ms: 4,
                  created_at: '2026-12-01T21:00:05Z',
                },
              ],
              total_count: 1,
            })
          );
        }
        if (callCount === 3) {
          // Deferred refresh to assert loading / disabled / duplicate click suppression
          return new Promise<Response>((resolve) => {
            pendingResolve = resolve;
          });
        }
        // Call 4: simulated failure
        return Promise.resolve(
          new Response(JSON.stringify({ error: { message: 'Temporary hub error' } }), {
            status: 500,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const outcomesEl = document.createElement(
      'scion-message-policy-outcomes'
    ) as ScionMessagePolicyOutcomes;
    outcomesEl.projectId = 'proj-1';
    outcomesEl.initialPolicyId = 'pol-1';
    document.body.appendChild(outcomesEl);

    await vi.waitFor(() => {
      expect(outcomesEl.shadowRoot?.querySelector('[data-outcome-row="dec-initial"]')).toBeTruthy();
    });

    // Apply mode=enforce filter
    const modeSel = outcomesEl.shadowRoot!.querySelector(
      '[data-outcome-filter-mode]'
    ) as HTMLSelectElement;
    modeSel.value = 'enforce';
    modeSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await vi.waitFor(() => {
      expect(
        outcomesEl.shadowRoot?.querySelector('[data-outcome-row="dec-filtered"]')
      ).toBeTruthy();
    });

    // Click Refresh -> starts deferred fetch with preserved filters, disables button, ignores duplicate click
    const refreshBtn = outcomesEl.shadowRoot!.querySelector(
      '[data-outcomes-refresh]'
    ) as HTMLButtonElement;
    expect(refreshBtn).not.toBeNull();
    expect(refreshBtn.hasAttribute('disabled')).toBe(false);

    refreshBtn.click();
    await outcomesEl.updateComplete;

    expect(refreshBtn.hasAttribute('disabled')).toBe(true);
    expect(refreshBtn.hasAttribute('loading')).toBe(true);
    expect(outcomesEl.shadowRoot?.querySelector('.loading-state')).toBeTruthy();

    // Duplicate click while loading must not fire a second request
    refreshBtn.click();
    await outcomesEl.updateComplete;
    expect(callCount).toBe(3);

    // Resolve refresh with a newly arrived decision
    pendingResolve!(
      jsonResponse({
        decisions: [
          {
            id: 'dec-refreshed',
            policy_id: 'pol-1',
            policy_name: 'Policy One',
            policy_revision: 1,
            mode: 'enforce',
            surface: 'agent_to_user',
            sender_kind: 'agent',
            sender_id: 'a1',
            recipient_kind: 'user',
            recipient_id: 'u1',
            class: 'violation',
            action: 'rejected',
            elapsed_ms: 3,
            created_at: '2026-12-01T21:00:10Z',
          },
        ],
        total_count: 1,
      })
    );

    await vi.waitFor(() => {
      expect(
        outcomesEl.shadowRoot?.querySelector('[data-outcome-row="dec-refreshed"]')
      ).toBeTruthy();
    });
    expect(refreshBtn.hasAttribute('disabled')).toBe(false);
    expect(decisionUrls[2]).toContain('policy_id=pol-1');
    expect(decisionUrls[2]).toContain('mode=enforce');
    expect(decisionUrls[2]).not.toContain('cursor=');

    // Click Refresh again -> failure shows error alert and re-enables Refresh
    refreshBtn.click();
    await vi.waitFor(() => {
      const errBox = outcomesEl.shadowRoot?.querySelector('[data-outcomes-error]');
      expect(errBox?.textContent).toContain('Temporary hub error');
    });
    expect(refreshBtn.hasAttribute('disabled')).toBe(false);
  });

  it('Observations manual Refresh resets pagination back to page 0 while preserving active filters', async () => {
    const decisionUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (!url.includes('/message-policies/decisions')) {
          return Promise.resolve(jsonResponse({}));
        }
        decisionUrls.push(url);
        const isPage2 = url.includes('cursor=cur-page-2');
        return Promise.resolve(
          jsonResponse({
            decisions: [
              {
                id: isPage2 ? 'dec-page-2' : 'dec-page-1',
                policy_id: 'pol-1',
                policy_name: 'Policy One',
                policy_revision: 1,
                mode: 'enforce',
                surface: 'agent_to_user',
                sender_kind: 'agent',
                sender_id: 'a1',
                recipient_kind: 'user',
                recipient_id: 'u1',
                class: 'violation',
                action: 'rejected',
                elapsed_ms: 4,
                created_at: '2026-12-01T21:00:00Z',
              },
            ],
            total_count: 2,
            next_cursor: isPage2 ? '' : 'cur-page-2',
          })
        );
      })
    );

    const outcomesEl = document.createElement(
      'scion-message-policy-outcomes'
    ) as ScionMessagePolicyOutcomes;
    outcomesEl.projectId = 'proj-1';
    outcomesEl.initialPolicyId = 'pol-1';
    document.body.appendChild(outcomesEl);

    await vi.waitFor(() => {
      expect(outcomesEl.shadowRoot?.querySelector('[data-outcome-row="dec-page-1"]')).toBeTruthy();
    });

    // Apply mode=enforce filter
    const modeSel = outcomesEl.shadowRoot!.querySelector(
      '[data-outcome-filter-mode]'
    ) as HTMLSelectElement;
    modeSel.value = 'enforce';
    modeSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await outcomesEl.updateComplete;
    await vi.waitFor(() => {
      expect(decisionUrls.at(-1)).toContain('mode=enforce');
      expect(
        outcomesEl.shadowRoot?.querySelector('[data-outcomes-refresh]')?.hasAttribute('disabled')
      ).toBe(false);
      expect(outcomesEl.shadowRoot?.querySelector('[data-outcomes-next]')).toBeTruthy();
    });

    // Page forward to page 2 -> cursor=cur-page-2, Previous becomes enabled
    (outcomesEl.shadowRoot!.querySelector('[data-outcomes-next]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(outcomesEl.shadowRoot?.querySelector('[data-outcome-row="dec-page-2"]')).toBeTruthy();
    });
    expect(decisionUrls.at(-1)).toContain('cursor=cur-page-2');
    expect(
      outcomesEl.shadowRoot!.querySelector('[data-outcomes-prev]')?.hasAttribute('disabled')
    ).toBe(false);

    // Click Refresh -> resets to page 0 (no cursor= param, Previous disabled) while keeping policy_id & mode
    (outcomesEl.shadowRoot!.querySelector('[data-outcomes-refresh]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(outcomesEl.shadowRoot?.querySelector('[data-outcome-row="dec-page-1"]')).toBeTruthy();
    });
    const refreshUrl = decisionUrls.at(-1)!;
    expect(refreshUrl).not.toContain('cursor=');
    expect(refreshUrl).toContain('policy_id=pol-1');
    expect(refreshUrl).toContain('mode=enforce');
    expect(
      outcomesEl.shadowRoot!.querySelector('[data-outcomes-prev]')?.hasAttribute('disabled')
    ).toBe(true);
  });
});
