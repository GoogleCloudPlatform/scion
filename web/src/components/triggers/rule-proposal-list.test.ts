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
import './rule-proposal-list.js';
import type { ScionRuleProposalList } from './rule-proposal-list.js';
import type { RuleProposalView } from './types.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeProposal(overrides: Partial<RuleProposalView> = {}): RuleProposalView {
  return {
    id: 'prop-12345678-aaaa-bbbb-cccc-000000000001',
    projectId: 'proj-1',
    consumer: 'trigger',
    targetId: 'trig-99999999-aaaa-bbbb-cccc-000000000001',
    baseRevision: 3,
    baseTargetDigest: 'sha256:base-digest-abc123',
    verb: 'update',
    content: JSON.stringify({ match: { types: ['webhook.deploy'] } }),
    contentDigest: 'sha256:content-digest-def456',
    proposerPrincipalKind: 'agent',
    proposerPrincipalId: 'agent-1',
    proposerLabel: 'deploy-bot',
    proposerDeleted: false,
    status: 'pending',
    decisionRef: 'dec-row-1',
    createdAt: '2026-04-10T10:00:00Z',
    updatedAt: '2026-04-10T10:00:00Z',
    expiresAt: '2026-04-13T10:00:00Z',
    summary: 'Update deploy webhook rule',
    diff: {
      targetName: 'deploy-alerts',
      targetStatus: 'active',
      before: { match: { types: ['webhook.received'] } },
      after: { match: { types: ['webhook.deploy'] } },
    },
    ...overrides,
  };
}

describe('scion-rule-proposal-list', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('lists pending proposals by default, supports status filter changes, and paginates with cursor', async () => {
    const requestedUrls: string[] = [];
    const p1 = makeProposal({ id: 'prop-11111111', summary: 'First proposal' });
    const p2 = makeProposal({
      id: 'prop-22222222',
      summary: 'Second proposal',
      targetId: undefined,
      diff: undefined,
      verb: 'create',
      proposerLabel: 'old-agent',
      proposerDeleted: true,
    });
    const p3 = makeProposal({
      id: 'prop-33333333',
      status: 'approved',
      decidedAt: '2026-04-11T12:00:00Z',
      approverPrincipalKind: 'user',
      approverPrincipalId: 'user-1',
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        requestedUrls.push(url);
        const parsed = new URL(url, 'http://localhost');
        const status = parsed.searchParams.get('status');
        const cursor = parsed.searchParams.get('cursor');

        if (status === 'pending' && !cursor) {
          return Promise.resolve(
            jsonResponse({
              proposals: [p1],
              nextCursor: 'cursor-page-2',
              totalCount: 2,
            })
          );
        }
        if (status === 'pending' && cursor === 'cursor-page-2') {
          return Promise.resolve(
            jsonResponse({
              proposals: [p2],
              nextCursor: '',
              totalCount: 2,
            })
          );
        }
        if (status === 'approved') {
          return Promise.resolve(
            jsonResponse({
              proposals: [p3],
              nextCursor: '',
              totalCount: 1,
            })
          );
        }
        // status === null (all)
        return Promise.resolve(
          jsonResponse({
            proposals: [p1, p3],
            nextCursor: '',
            totalCount: 2,
          })
        );
      })
    );

    const el = document.createElement('scion-rule-proposal-list') as ScionRuleProposalList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-row="prop-11111111"]')).toBeTruthy();
    });
    expect(requestedUrls[0]).toContain('/api/v1/projects/proj-1/rule-proposals?');
    expect(new URL(requestedUrls[0], 'http://localhost').searchParams.get('status')).toBe(
      'pending'
    );
    expect(el.shadowRoot?.querySelector('[data-proposal-count]')?.textContent?.trim()).toBe(
      '2 proposals'
    );

    // Load next page via cursor
    const loadMoreBtn = el.shadowRoot?.querySelector('[data-proposal-load-more]') as HTMLElement;
    expect(loadMoreBtn).toBeTruthy();
    loadMoreBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-row="prop-22222222"]')).toBeTruthy();
    });
    expect(el.shadowRoot?.querySelector('[data-proposal-load-more]')).toBeNull();
    const row2Text =
      el.shadowRoot?.querySelector('[data-proposal-row="prop-22222222"]')?.textContent ?? '';
    expect(row2Text).toContain('New trigger');
    expect(row2Text).toContain('old-agent (deleted)');

    // Switch status filter to approved
    const select = el.shadowRoot?.querySelector('[data-proposal-status-filter]') as HTMLElement & {
      value: string;
    };
    select.value = 'approved';
    select.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-row="prop-33333333"]')).toBeTruthy();
    });
    expect(el.shadowRoot?.querySelector('[data-proposal-row="prop-11111111"]')).toBeNull();

    // Switch status filter to all (omits status query param)
    select.value = 'all';
    select.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('tbody tr').length).toBe(2);
    });
    const lastUrl = new URL(requestedUrls[requestedUrls.length - 1], 'http://localhost');
    expect(lastUrl.searchParams.has('status')).toBe(false);
  });

  it('opens detail view with proposer, verb, target, base revision, diff summary, and approves via decision-answer path', async () => {
    let currentProposal = makeProposal({
      governsProposer: true,
      governsProposerReason: 'modifies trigger targeting proposer',
    });
    let answerCall: { url: string; body: Record<string, unknown> } | null = null;
    const decidedEvents: Array<{ proposalId: string; choice: string }> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (url.includes('/api/v1/decisions/dec-row-1/answer') && init?.method === 'POST') {
          answerCall = {
            url,
            body: JSON.parse(typeof init.body === 'string' ? init.body : '') as Record<
              string,
              unknown
            >,
          };
          currentProposal = {
            ...currentProposal,
            status: 'approved',
            approverPrincipalKind: 'user',
            approverPrincipalId: 'user-42',
            decidedAt: '2026-04-10T11:00:00Z',
          };
          return Promise.resolve(
            jsonResponse({
              decision: { rowId: 'dec-row-1', status: 'withdrawn' },
            })
          );
        }
        if (url.includes(`/rule-proposals/${encodeURIComponent(currentProposal.id)}`)) {
          return Promise.resolve(jsonResponse({ proposal: currentProposal }));
        }
        if (url.includes('/rule-proposals')) {
          return Promise.resolve(
            jsonResponse({
              proposals: currentProposal.status === 'pending' ? [currentProposal] : [],
              totalCount: currentProposal.status === 'pending' ? 1 : 0,
            })
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    const el = document.createElement('scion-rule-proposal-list') as ScionRuleProposalList;
    el.projectId = 'proj-1';
    el.addEventListener('proposal-decided', (e) => {
      decidedEvents.push((e as CustomEvent<{ proposalId: string; choice: string }>).detail);
    });
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-inspect-btn]')).toBeTruthy();
    });

    const inspectBtn = el.shadowRoot?.querySelector('[data-proposal-inspect-btn]') as HTMLElement;
    inspectBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-diff]')).toBeTruthy();
    });

    const dialogText = el.shadowRoot?.querySelector('sl-dialog')?.textContent ?? '';
    expect(dialogText).toContain('deploy-bot');
    expect(dialogText).toContain('deploy-alerts');
    expect(dialogText).toContain('sha256:content-digest-def456');
    expect(dialogText).toContain('modifies trigger targeting proposer');
    expect(
      el.shadowRoot?.querySelector('[data-proposal-diff-side="before"]')?.textContent
    ).toContain('webhook.received');
    expect(
      el.shadowRoot?.querySelector('[data-proposal-diff-side="after"]')?.textContent
    ).toContain('webhook.deploy');
    // Out-of-scope withdraw button must not exist
    expect(dialogText.toLowerCase()).not.toContain('withdraw');

    // Approve via existing decision-answer endpoint
    const approveBtn = el.shadowRoot?.querySelector('[data-proposal-approve-btn]') as HTMLElement;
    expect(approveBtn).toBeTruthy();
    approveBtn.click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-proposal-detail-status]')?.textContent?.trim()
      ).toBe('approved');
    });

    expect(answerCall).not.toBeNull();
    expect(answerCall!.url).toBe('/api/v1/decisions/dec-row-1/answer');
    expect(answerCall!.body.choice_id).toBe('approve');
    expect(typeof answerCall!.body.idempotency_key).toBe('string');
    expect((answerCall!.body.idempotency_key as string).length).toBeGreaterThan(0);
    expect(decidedEvents).toEqual([{ proposalId: currentProposal.id, choice: 'approve' }]);
    // Review controls disappear once approved
    expect(el.shadowRoot?.querySelector('[data-proposal-review-section]')).toBeNull();
  });

  it('rejects a pending proposal with optional reason via decision-answer path', async () => {
    let currentProposal = makeProposal();
    let answerBody: Record<string, unknown> | null = null;

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (url.includes('/api/v1/decisions/dec-row-1/answer') && init?.method === 'POST') {
          answerBody = JSON.parse(typeof init.body === 'string' ? init.body : '') as Record<
            string,
            unknown
          >;
          currentProposal = {
            ...currentProposal,
            status: 'rejected',
            approverPrincipalKind: 'user',
            approverPrincipalId: 'user-42',
            decidedAt: '2026-04-10T11:30:00Z',
          };
          return Promise.resolve(
            jsonResponse({
              decision: { rowId: 'dec-row-1', status: 'withdrawn' },
            })
          );
        }
        if (url.includes(`/rule-proposals/${encodeURIComponent(currentProposal.id)}`)) {
          return Promise.resolve(jsonResponse({ proposal: currentProposal }));
        }
        return Promise.resolve(jsonResponse({ proposals: [currentProposal], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-rule-proposal-list') as ScionRuleProposalList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-inspect-btn]')).toBeTruthy();
    });

    (el.shadowRoot?.querySelector('[data-proposal-inspect-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-reject-reason]')).toBeTruthy();
    });

    const reasonInput = el.shadowRoot?.querySelector(
      '[data-proposal-reject-reason]'
    ) as HTMLElement & { value: string };
    reasonInput.value = 'Too broad for production';
    reasonInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-proposal-reject-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-proposal-detail-status]')?.textContent?.trim()
      ).toBe('rejected');
    });

    expect(answerBody).not.toBeNull();
    expect(answerBody!.choice_id).toBe('reject');
    expect(answerBody!.comment).toBe('Too broad for production');
  });

  it('surfaces 409 conflict errors and refreshes stale proposal state', async () => {
    let currentProposal = makeProposal();

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (url.includes('/api/v1/decisions/dec-row-1/answer') && init?.method === 'POST') {
          currentProposal = { ...currentProposal, status: 'stale' };
          return Promise.resolve(
            jsonResponse(
              {
                error: {
                  code: 'proposal_stale',
                  message:
                    'target trigger changed since proposal was created; proposal marked stale',
                },
              },
              409
            )
          );
        }
        if (url.includes(`/rule-proposals/${encodeURIComponent(currentProposal.id)}`)) {
          return Promise.resolve(jsonResponse({ proposal: currentProposal }));
        }
        return Promise.resolve(jsonResponse({ proposals: [currentProposal], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-rule-proposal-list') as ScionRuleProposalList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-inspect-btn]')).toBeTruthy();
    });
    (el.shadowRoot?.querySelector('[data-proposal-inspect-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-approve-btn]')).toBeTruthy();
    });
    (el.shadowRoot?.querySelector('[data-proposal-approve-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-proposal-detail-status]')?.textContent?.trim()
      ).toBe('stale');
    });
    // Review controls are removed after status transitions to stale,
    // while the conflict error alert remains visible in the dialog.
    expect(el.shadowRoot?.querySelector('[data-proposal-review-section]')).toBeNull();
    const errorAlert = el.shadowRoot?.querySelector('[data-proposal-action-error]');
    expect(errorAlert).toBeTruthy();
    expect(errorAlert?.textContent).toContain(
      'target trigger changed since proposal was created; proposal marked stale'
    );
  });

  it('shows action error and re-enables review buttons on non-409 decision-answer failure', async () => {
    const p1 = makeProposal();

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (url.includes('/api/v1/decisions/dec-row-1/answer') && init?.method === 'POST') {
          return Promise.resolve(
            jsonResponse(
              {
                error: {
                  code: 'internal_error',
                  message: 'hub database temporarily unavailable',
                },
              },
              500
            )
          );
        }
        if (url.includes(`/rule-proposals/${encodeURIComponent(p1.id)}`)) {
          return Promise.resolve(jsonResponse({ proposal: p1 }));
        }
        return Promise.resolve(jsonResponse({ proposals: [p1], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-rule-proposal-list') as ScionRuleProposalList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-inspect-btn]')).toBeTruthy();
    });
    (el.shadowRoot?.querySelector('[data-proposal-inspect-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-approve-btn]')).toBeTruthy();
    });
    (el.shadowRoot?.querySelector('[data-proposal-approve-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-action-error]')).toBeTruthy();
    });
    expect(el.shadowRoot?.querySelector('[data-proposal-action-error]')?.textContent).toContain(
      'hub database temporarily unavailable'
    );
    const approveBtn = el.shadowRoot?.querySelector('[data-proposal-approve-btn]') as HTMLElement;
    const rejectBtn = el.shadowRoot?.querySelector('[data-proposal-reject-btn]') as HTMLElement;
    expect(approveBtn.hasAttribute('disabled')).toBe(false);
    expect(rejectBtn.hasAttribute('disabled')).toBe(false);
  });

  it('renders error state with Retry on 500 from list endpoint without dispatching proposals-unavailable', async () => {
    let attempts = 0;
    const p1 = makeProposal();
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation(() => {
        attempts++;
        if (attempts === 1) {
          return Promise.resolve(
            jsonResponse({ error: { message: 'internal server error' } }, 500)
          );
        }
        return Promise.resolve(jsonResponse({ proposals: [p1], totalCount: 1 }));
      })
    );

    let unavailableCount = 0;
    const el = document.createElement('scion-rule-proposal-list') as ScionRuleProposalList;
    el.projectId = 'proj-1';
    el.addEventListener('proposals-unavailable', () => {
      unavailableCount++;
    });
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('.error-state')).toBeTruthy();
    });
    expect(unavailableCount).toBe(0);
    expect(el.shadowRoot?.querySelector('.error-details')?.textContent).toContain(
      'internal server error'
    );

    const retryBtn = el.shadowRoot?.querySelector('.error-state sl-button') as HTMLElement;
    expect(retryBtn).toBeTruthy();
    retryBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector(`[data-proposal-row="${p1.id}"]`)).toBeTruthy();
    });
    expect(unavailableCount).toBe(0);
  });

  it('shows caller-scope notice and hides review buttons for agent-mode callers', async () => {
    const p1 = makeProposal();
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes(`/rule-proposals/${encodeURIComponent(p1.id)}`)) {
          return Promise.resolve(jsonResponse({ proposal: p1 }));
        }
        return Promise.resolve(jsonResponse({ scope: 'caller', proposals: [p1], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-rule-proposal-list') as ScionRuleProposalList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-caller-scope]')).toBeTruthy();
    });

    (el.shadowRoot?.querySelector('[data-proposal-inspect-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-detail-status]')).toBeTruthy();
    });
    expect(el.shadowRoot?.querySelector('[data-proposal-review-section]')).toBeNull();
  });

  it('dispatches proposals-unavailable when list endpoint returns 404', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(jsonResponse({ error: { message: 'not found' } }, 404))
    );

    let unavailableCount = 0;
    const el = document.createElement('scion-rule-proposal-list') as ScionRuleProposalList;
    el.projectId = 'proj-1';
    el.addEventListener('proposals-unavailable', () => {
      unavailableCount++;
    });
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(unavailableCount).toBe(1);
    });
  });

  it('ignores bubbled sl-hide events from nested elements inside the detail dialog', async () => {
    const p1 = makeProposal();
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes(`/rule-proposals/${encodeURIComponent(p1.id)}`)) {
          return Promise.resolve(jsonResponse({ proposal: p1 }));
        }
        return Promise.resolve(jsonResponse({ proposals: [p1], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-rule-proposal-list') as ScionRuleProposalList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proposal-inspect-btn]')).toBeTruthy();
    });
    (el.shadowRoot?.querySelector('[data-proposal-inspect-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-dialog')?.hasAttribute('open')).toBe(true);
    });

    const innerEl = el.shadowRoot?.querySelector('[data-proposal-detail-status]') as HTMLElement;
    innerEl.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('sl-dialog')?.hasAttribute('open')).toBe(true);
  });
});
