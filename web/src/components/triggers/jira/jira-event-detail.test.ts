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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import type { TriggerEventDetail } from '../types.js';
import { buildSafeJiraIssueUrl } from './types.js';
import { clearJiraSiteUrlCacheForTests, type ScionJiraEventDetail } from './jira-event-detail.js';

function jsonResponse(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

describe('buildSafeJiraIssueUrl', () => {
  it('builds a validated https browse URL when site_url, event site, and issue_key are valid', () => {
    expect(
      buildSafeJiraIssueUrl('https://acme.atlassian.net', 'acme.atlassian.net', 'ENG-42')
    ).toBe('https://acme.atlassian.net/browse/ENG-42');
    expect(
      buildSafeJiraIssueUrl(
        'https://ACME.atlassian.net/jira',
        'https://acme.atlassian.net',
        'OPS_2-999'
      )
    ).toBe('https://acme.atlassian.net/browse/OPS_2-999');
    expect(buildSafeJiraIssueUrl('https://acme.atlassian.net', undefined, 'ABC-1')).toBe(
      'https://acme.atlassian.net/browse/ABC-1'
    );
  });

  it('rejects non-https schemes, credentials, host mismatches, and malformed issue keys', () => {
    expect(
      buildSafeJiraIssueUrl('http://acme.atlassian.net', 'acme.atlassian.net', 'ENG-42')
    ).toBeNull();
    expect(buildSafeJiraIssueUrl('javascript:alert(1)', undefined, 'ENG-42')).toBeNull();
    expect(
      buildSafeJiraIssueUrl('https://user:pass@acme.atlassian.net', undefined, 'ENG-42')
    ).toBeNull();
    expect(
      buildSafeJiraIssueUrl('https://acme.atlassian.net', 'evil.atlassian.net', 'ENG-42')
    ).toBeNull();
    expect(
      buildSafeJiraIssueUrl('https://acme.atlassian.net', 'http://acme.atlassian.net', 'ENG-42')
    ).toBeNull();
    expect(
      buildSafeJiraIssueUrl('https://acme.atlassian.net', 'acme.atlassian.net/evil', 'ENG-42')
    ).toBeNull();
    expect(
      buildSafeJiraIssueUrl('https://acme.atlassian.net', 'acme.atlassian.net', '../admin')
    ).toBeNull();
    expect(
      buildSafeJiraIssueUrl('https://acme.atlassian.net', 'acme.atlassian.net', 'eng-42')
    ).toBeNull();
    expect(
      buildSafeJiraIssueUrl('https://acme.atlassian.net', 'acme.atlassian.net', 'ENG-42?x=1')
    ).toBeNull();
    expect(buildSafeJiraIssueUrl('', 'acme.atlassian.net', 'ENG-42')).toBeNull();
  });
});

describe('ScionJiraEventDetail', () => {
  let el: ScionJiraEventDetail | null = null;

  beforeAll(async () => {
    await import('./jira-event-detail.js');
  });

  afterEach(() => {
    el?.remove();
    el = null;
    clearJiraSiteUrlCacheForTests();
    vi.restoreAllMocks();
  });

  function makeEvent(overrides?: Partial<TriggerEventDetail>): TriggerEventDetail {
    return {
      id: 'ev-1',
      projectId: 'proj-1',
      source: { kind: 'jira', id: 'cloud-1' },
      type: 'jira.issue.updated',
      subject: 'issue/10001',
      dedupKey: 'jira:deliv-1',
      occurredAt: '2026-12-05T15:00:00Z',
      receivedAt: '2026-12-05T15:00:01Z',
      attributes: {
        site: 'acme.atlassian.net',
        issue_key: 'ENG-42',
        summary: 'Fix webhook retry backoff',
        status_from: 'To Do',
        status_to: 'In Progress',
      },
      lists: {
        labels: ['backend', 'urgent'],
        labels_added: ['urgent'],
        changed_fields: ['status', 'labels'],
      },
      payloadBytes: 512,
      status: 'processed',
      matchCount: 1,
      fireCount: 1,
      createdAt: '2026-12-05T15:00:01Z',
      ...overrides,
    };
  }

  it('fetches and caches site_url from /api/v1/projects/{id}/jira and renders safe external link + metadata', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        jsonResponse({ site_configured: true, site_url: 'https://acme.atlassian.net' })
      );

    el = document.createElement('scion-jira-event-detail') as ScionJiraEventDetail;
    el.event = makeEvent();
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const link = el!.shadowRoot?.querySelector(
        '[data-testid="jira-issue-link"]'
      ) as HTMLAnchorElement | null;
      expect(link).not.toBeNull();
      expect(link?.getAttribute('href')).toBe('https://acme.atlassian.net/browse/ENG-42');
      expect(link?.getAttribute('target')).toBe('_blank');
      expect(link?.getAttribute('rel')).toBe('noopener noreferrer');
    });

    expect(el.shadowRoot?.querySelector('[data-testid="jira-issue-summary"]')?.textContent).toBe(
      'Fix webhook retry backoff'
    );
    expect(el.shadowRoot?.querySelector('[data-testid="jira-status-display"]')?.textContent).toBe(
      'To Do → In Progress'
    );
    expect(el.shadowRoot?.querySelector('[data-testid="jira-list-labels"]')?.textContent).toBe(
      'backend, urgent'
    );

    // Second component for the same projectId uses the cache (only 1 fetch total).
    const el2 = document.createElement('scion-jira-event-detail') as ScionJiraEventDetail;
    el2.event = makeEvent({ id: 'ev-2' });
    document.body.appendChild(el2);
    await el2.updateComplete;
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    el2.remove();
  });

  it('renders issue_key as plain text (no <a>) when event site mismatches configured site_url', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(() =>
      jsonResponse({ site_configured: true, site_url: 'https://acme.atlassian.net' })
    );

    el = document.createElement('scion-jira-event-detail') as ScionJiraEventDetail;
    el.event = makeEvent({
      attributes: {
        site: 'evil.attacker.example',
        issue_key: 'ENG-42',
        summary: 'Spoofed site',
      },
    });
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el!.shadowRoot?.querySelector('[data-testid="jira-issue-key-plain"]')?.textContent?.trim()
      ).toBe('ENG-42');
    });
    expect(el.shadowRoot?.querySelector('a')).toBeNull();
  });

  it('does not negative-cache transient 500 errors and clears siteUrl before fetching an uncached project', async () => {
    let proj2Calls = 0;
    let resolveProj3: ((res: Response) => void) | null = null;
    vi.spyOn(globalThis, 'fetch').mockImplementation((url) => {
      const p = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (p === '/api/v1/projects/proj-2/jira') {
        proj2Calls += 1;
        if (proj2Calls === 1) {
          return jsonResponse({ error: { message: 'transient' } }, 500);
        }
        return jsonResponse({ site_configured: true, site_url: 'https://acme.atlassian.net' });
      }
      if (p === '/api/v1/projects/proj-3/jira') {
        return new Promise<Response>((resolve) => {
          resolveProj3 = resolve;
        });
      }
      return jsonResponse({}, 404);
    });

    // First attempt on proj-2 gets 500 -> renders plain text, not cached
    el = document.createElement('scion-jira-event-detail') as ScionJiraEventDetail;
    el.event = makeEvent({ projectId: 'proj-2' });
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(proj2Calls).toBe(1);
    });
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('a')).toBeNull();

    // Second mount for proj-2 retries and succeeds
    el.remove();
    el = document.createElement('scion-jira-event-detail') as ScionJiraEventDetail;
    el.event = makeEvent({ projectId: 'proj-2' });
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(proj2Calls).toBe(2);
      expect(el!.shadowRoot?.querySelector('[data-testid="jira-issue-link"]')).not.toBeNull();
    });

    // Switching to uncached proj-3 clears siteUrl immediately while loading
    el.event = makeEvent({ projectId: 'proj-3' });
    await vi.waitFor(() => {
      expect(resolveProj3).not.toBeNull();
    });
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('a')).toBeNull();

    resolveProj3!(
      new Response(
        JSON.stringify({ site_configured: true, site_url: 'https://acme.atlassian.net' }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    await vi.waitFor(() => {
      expect(el!.shadowRoot?.querySelector('[data-testid="jira-issue-link"]')).not.toBeNull();
    });
  });
});
