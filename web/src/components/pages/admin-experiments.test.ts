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
import type { ScionAdminExperiments } from './admin-experiments.js';
import { setPreferredTimeZone } from '../../utils/time.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  isFeatureEnabled,
  resetServerFlagStateForTests,
} from '../../utils/feature-flags.js';

// ── Fixtures ──

function makeEntry(overrides: Record<string, unknown> = {}) {
  return {
    name: 'web.fixture_flag',
    title: 'Fixture experiment',
    description: 'Used only in admin-experiments tests.',
    layers: ['web'],
    stage: 'beta',
    default: true,
    override: null,
    enabled: true,
    issue: 'ptone/scion#1662',
    owner: 'web',
    review_by: '2026-12-31',
    review_overdue: false,
    ...overrides,
  };
}

function makeResponse(overrides: Record<string, unknown> = {}) {
  return {
    revision: 1,
    malformed: false,
    experiments: [makeEntry()],
    unknown_overrides: {},
    updated_at: null,
    updated_by: null,
    ...overrides,
  };
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function shadowText(el: HTMLElement): string {
  return el.shadowRoot?.textContent ?? '';
}

function query(el: HTMLElement, selector: string): Element | null {
  return el.shadowRoot?.querySelector(selector) ?? null;
}

function queryAll(el: HTMLElement, selector: string): Element[] {
  return Array.from(el.shadowRoot?.querySelectorAll(selector) ?? []);
}

async function createElement(): Promise<ScionAdminExperiments> {
  const el = document.createElement('scion-admin-experiments') as ScionAdminExperiments;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

async function activate(el: ScionAdminExperiments): Promise<void> {
  el.active = true;
  await el.updateComplete;
  // Flush the fetch + any follow-on GET reload.
  await new Promise((r) => setTimeout(r, 0));
  await el.updateComplete;
}

describe('scion-admin-experiments', () => {
  let element: ScionAdminExperiments | null = null;

  beforeAll(async () => {
    await import('./admin-experiments.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('does not fetch until active becomes true (lazy load)', async () => {
    const fetchMock = vi.fn(() => Promise.resolve(jsonResponse(makeResponse())));
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    await new Promise((r) => setTimeout(r, 0));
    expect(fetchMock).not.toHaveBeenCalled();

    await activate(element);
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining('/api/v1/admin/experiments'),
      expect.any(Object)
    );
  });

  it('fetches only once across repeated active=true transitions', async () => {
    const fetchMock = vi.fn(() => Promise.resolve(jsonResponse(makeResponse())));
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    await activate(element);
    expect(fetchMock).toHaveBeenCalledTimes(1);

    element.active = false;
    await element.updateComplete;
    element.active = true;
    await element.updateComplete;
    await new Promise((r) => setTimeout(r, 0));
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it('shows "Loading experiments…" while the initial GET is pending, not the empty state', async () => {
    let resolveGet!: (r: Response) => void;
    const fetchMock = vi.fn(
      () =>
        new Promise<Response>((r) => {
          resolveGet = r;
        })
    );
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    element.active = true;
    await element.updateComplete;
    // Setting `active` triggers a render, then `updated()` calls `load()`,
    // which synchronously flips `loading` before the first `await` inside
    // it — a cascading update that this `updateComplete` resolution doesn't
    // itself wait for, so flush one more microtask/update cycle.
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;

    expect(shadowText(element)).toContain('Loading experiments');
    expect(shadowText(element)).not.toContain('No experiments are currently registered.');

    resolveGet(jsonResponse(makeResponse()));
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;
    expect(shadowText(element)).not.toContain('Loading experiments');
  });

  it('renders the normal state: title, description, badges, issue link, switch', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(jsonResponse(makeResponse())))
    );
    element = await createElement();
    await activate(element);

    const text = shadowText(element);
    expect(text).toContain('Fixture experiment');
    expect(text).toContain('web.fixture_flag');
    expect(text).toContain('Used only in admin-experiments tests');
    const link = query(element, 'a[href*="github.com"]');
    expect(link?.getAttribute('href')).toBe('https://github.com/ptone/scion/issues/1662');
    const switchEl = query(element, 'sl-switch');
    expect(switchEl).toBeTruthy();
    // The accessible name comes from sl-switch's default slot, which its
    // shadow template wraps in a <label> together with the control — a
    // plain `aria-label` attribute on the host is not forwarded into the
    // shadow root and is not exposed as the control's accessible name in a
    // real browser. jsdom/happy-dom don't compute accessible names across
    // shadow boundaries, so this only checks the slotted text is present;
    // `web/e2e/experiments.spec.ts` asserts the real accessible name via
    // `getByRole('switch', { name })` against the real browser.
    expect(switchEl?.querySelector('.sr-only')?.textContent).toBe('Enable Fixture experiment');
  });

  it('renders a row without layer badges instead of throwing when layers is missing', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(makeResponse({ experiments: [makeEntry({ layers: undefined })] }))
        )
      )
    );
    element = await createElement();
    await activate(element);

    expect(shadowText(element)).toContain('Fixture experiment');
    expect(query(element, 'sl-badge[variant="primary"]')).toBeNull();
  });

  it('shows the empty state when no experiments are registered', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(jsonResponse(makeResponse({ experiments: [] }))))
    );
    element = await createElement();
    await activate(element);
    expect(shadowText(element)).toContain('No experiments are currently registered.');
  });

  it('403 state: shows the permission message and no switches', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(jsonResponse({}, 403)))
    );
    element = await createElement();
    await activate(element);

    expect(shadowText(element)).toContain('hub.experiments.update');
    expect(query(element, 'sl-switch')).toBeNull();
  });

  it('tab-level attribution: shows "Last changed by" with a formatted time and the ISO value in a title', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(
            makeResponse({ updated_at: '2026-09-01T00:00:00Z', updated_by: 'admin@x.com' })
          )
        )
      )
    );
    element = await createElement();
    await activate(element);

    expect(shadowText(element)).toContain('Last changed by admin@x.com at');
    const timeSpan = query(element, '.attribution span');
    expect(timeSpan?.getAttribute('title')).toBe('2026-09-01T00:00:00Z');
    // Displayed text is a human-formatted date/time, not the raw ISO string
    // with its nanosecond-precision fractional seconds.
    expect(timeSpan?.textContent).not.toBe('2026-09-01T00:00:00Z');
    expect(timeSpan?.textContent?.length).toBeGreaterThan(0);
  });

  it('tab-level attribution: renders in the display zone, 24-hour, and follows a zone change', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(
            // Midnight in Tokyo (UTC+9); the browser zone is pinned to UTC.
            makeResponse({ updated_at: '2026-09-01T15:00:00Z', updated_by: 'admin@x.com' })
          )
        )
      )
    );
    setPreferredTimeZone('Asia/Tokyo');
    try {
      element = await createElement();
      await activate(element);
      const timeSpan = () => query(element!, '.attribution span');
      expect(timeSpan()?.textContent).toBe('Sep 2, 2026, 00:00 (Asia/Tokyo)');

      setPreferredTimeZone('America/New_York');
      await element.updateComplete;
      expect(timeSpan()?.textContent).toBe('Sep 1, 2026, 11:00 (America/New_York)');
    } finally {
      setPreferredTimeZone('');
    }
  });

  it('falls back to the raw string if updated_at does not parse as a date', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(makeResponse({ updated_at: 'not-a-date', updated_by: 'admin@x.com' }))
        )
      )
    );
    element = await createElement();
    await activate(element);

    const timeSpan = query(element, '.attribution span');
    expect(timeSpan?.textContent).toBe('not-a-date');
  });

  it('shows "unknown" for the attribution name if updated_by is null while updated_at is set', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(makeResponse({ updated_at: '2026-09-01T00:00:00Z', updated_by: null }))
        )
      )
    );
    element = await createElement();
    await activate(element);

    expect(shadowText(element)).toContain('Last changed by unknown at');
  });

  it('shows "unknown" for the attribution name if updated_by is an empty string', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(makeResponse({ updated_at: '2026-09-01T00:00:00Z', updated_by: '' }))
        )
      )
    );
    element = await createElement();
    await activate(element);

    expect(shadowText(element)).toContain('Last changed by unknown at');
  });

  it('does not show attribution when there is no stored row', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(jsonResponse(makeResponse())))
    );
    element = await createElement();
    await activate(element);
    expect(shadowText(element)).not.toContain('Last changed by');
  });

  it('shows "Reset to default" only when an override exists', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(jsonResponse(makeResponse({ experiments: [makeEntry()] }))))
    );
    element = await createElement();
    await activate(element);
    expect(shadowText(element)).not.toContain('Reset to default');

    element.remove();
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(
            makeResponse({ experiments: [makeEntry({ override: false, enabled: false })] })
          )
        )
      )
    );
    element = await createElement();
    await activate(element);
    expect(shadowText(element)).toContain('Reset to default');
  });

  it('shows the review-overdue warning', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(makeResponse({ experiments: [makeEntry({ review_overdue: true })] }))
        )
      )
    );
    element = await createElement();
    await activate(element);
    expect(shadowText(element)).toContain('Review overdue');
  });

  it('shows a warning sl-alert when entry.warning is set and omits it when absent', async () => {
    const warningText =
      '2 online brokers do not report homes: nfs (persistent NFS homes are not active for new agents on those brokers).';
    const expWithWarning = makeEntry({
      name: 'hub.k8s_nfs_home',
      title: 'Persistent agent home on Kubernetes',
      layers: ['server'],
      warning: warningText,
    });
    const expWithoutWarning = makeEntry({
      name: 'web.fixture_flag',
      title: 'Fixture experiment',
    });

    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(makeResponse({ experiments: [expWithWarning, expWithoutWarning] }))
        )
      )
    );

    element = await createElement();
    await activate(element);

    const rows = queryAll(element, '.row');
    expect(rows).toHaveLength(2);

    const alertsInFirst = rows[0].querySelectorAll('sl-alert[variant="warning"][open]');
    expect(alertsInFirst).toHaveLength(1);
    expect(alertsInFirst[0].textContent?.trim()).toBe(warningText);

    const alertsInSecond = rows[1].querySelectorAll('sl-alert[variant="warning"]');
    expect(alertsInSecond).toHaveLength(0);
  });

  it('renders both entry.warning and review-overdue alerts when both are set', async () => {
    const warningText =
      '1 online broker does not report homes: nfs (persistent NFS homes are not active for new agents on that broker).';
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(
            makeResponse({
              experiments: [makeEntry({ review_overdue: true, warning: warningText })],
            })
          )
        )
      )
    );

    element = await createElement();
    await activate(element);

    const alerts = queryAll(element, '.row sl-alert[variant="warning"][open]');
    expect(alerts).toHaveLength(2);
    expect(alerts[0].textContent?.trim()).toBe(warningText);
    expect(alerts[1].textContent?.trim()).toBe('Review overdue');
  });

  it('clears entry.warning after toggling the experiment off returns no warning', async () => {
    const warningText =
      '1 online broker does not report homes: nfs (persistent NFS homes are not active for new agents on that broker).';
    const initialEntry = makeEntry({
      name: 'hub.k8s_nfs_home',
      title: 'Persistent agent home on Kubernetes',
      layers: ['server'],
      default: true,
      override: null,
      enabled: true,
      warning: warningText,
    });
    const updatedEntry = {
      ...initialEntry,
      override: false,
      enabled: false,
      warning: undefined,
    };

    vi.stubGlobal(
      'fetch',
      vi.fn((_url: string, init?: RequestInit) => {
        if (init?.method === 'PUT') {
          return Promise.resolve(
            jsonResponse(makeResponse({ revision: 2, experiments: [updatedEntry] }))
          );
        }
        return Promise.resolve(jsonResponse(makeResponse({ experiments: [initialEntry] })));
      })
    );

    element = await createElement();
    await activate(element);
    expect(queryAll(element, '.row sl-alert[variant="warning"][open]')).toHaveLength(1);

    const switchEl = query(element, 'sl-switch') as HTMLElement & { checked: boolean };
    switchEl.checked = false;
    switchEl.dispatchEvent(new Event('sl-change'));
    await element.updateComplete;
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;

    expect(queryAll(element, '.row sl-alert[variant="warning"]')).toHaveLength(0);
  });

  it('shows the unknown_overrides note when non-empty', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(makeResponse({ unknown_overrides: { 'hub.future_thing': true } }))
        )
      )
    );
    element = await createElement();
    await activate(element);
    expect(shadowText(element)).toContain('hub.future_thing');
    expect(shadowText(element)).toContain('not known to this hub version');
  });

  it('toggling a switch sends a PUT with the current revision and applies the response optimistically then authoritatively', async () => {
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      if (init?.method === 'PUT') {
        const body = JSON.parse(init.body as string);
        expect(body).toEqual({
          overrides: { 'web.fixture_flag': false },
          expected_revision: 1,
        });
        return Promise.resolve(
          jsonResponse(
            makeResponse({
              revision: 2,
              experiments: [makeEntry({ override: false, enabled: false })],
              updated_at: '2026-09-01T00:00:00Z',
              updated_by: 'admin@x.com',
            })
          )
        );
      }
      return Promise.resolve(jsonResponse(makeResponse()));
    });
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    await activate(element);

    const sw = query(element, 'sl-switch') as HTMLElement;
    sw.dispatchEvent(new CustomEvent('sl-change'));
    await element.updateComplete;
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;

    expect(shadowText(element)).toContain('Last changed by admin@x.com');
    expect(shadowText(element)).toContain('Reset to default');
  });

  it('a toggle on a second row made after the first write resolves carries the revision the first write returned', async () => {
    const rowA = makeEntry({ name: 'web.fixture_flag' });
    const rowB = makeEntry({
      name: 'hub.test_gate',
      title: 'Test gate',
      layers: ['server'],
    });
    // Recorded here and asserted outside the mock: a failing `expect` inside
    // the mock throws into `apiFetch`, and the component's own `catch` in
    // `setOverride` swallows it (reverts and reloads) instead of failing the
    // test, so this body cannot be inspected safely from inside the mock.
    const putBodies: Array<{
      overrides: Record<string, boolean | null>;
      expected_revision: number;
    }> = [];
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      if (init?.method === 'PUT') {
        const body = JSON.parse(init.body as string) as {
          overrides: Record<string, boolean | null>;
          expected_revision: number;
        };
        putBodies.push(body);
        if ('web.fixture_flag' in body.overrides) {
          return Promise.resolve(
            jsonResponse(
              makeResponse({
                revision: 2,
                experiments: [rowA, rowB].map((e) =>
                  e.name === 'web.fixture_flag' ? { ...e, override: false, enabled: false } : e
                ),
              })
            )
          );
        }
        return Promise.resolve(
          jsonResponse(
            makeResponse({
              revision: 3,
              experiments: [
                { ...rowA, override: false, enabled: false },
                { ...rowB, override: false, enabled: false },
              ],
            })
          )
        );
      }
      return Promise.resolve(jsonResponse(makeResponse({ experiments: [rowA, rowB] })));
    });
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    await activate(element);

    const switches = queryAll(element, 'sl-switch');
    expect(switches).toHaveLength(2);

    (switches[0] as HTMLElement).dispatchEvent(new CustomEvent('sl-change'));
    await element.updateComplete;
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;

    (switches[1] as HTMLElement).dispatchEvent(new CustomEvent('sl-change'));
    await element.updateComplete;
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;

    // The real assertion: the second write's expected_revision is the
    // revision the first write's response returned (2), not the
    // original-GET revision (1) both rows started with.
    expect(putBodies).toEqual([
      { overrides: { 'web.fixture_flag': false }, expected_revision: 1 },
      { overrides: { 'hub.test_gate': false }, expected_revision: 2 },
    ]);
    // Neither write reverted (no error banner, both rows show "overridden"),
    // which would not hold if either write had been rejected and reloaded.
    expect(element.shadowRoot?.querySelector('sl-alert[variant="danger"]')).toBeNull();
    expect(shadowText(element)).toContain('Test gate');
    const captions = Array.from(element.shadowRoot?.querySelectorAll('.caption') ?? []).map(
      (c) => c.textContent
    );
    expect(captions.filter((c) => c?.includes('overridden'))).toHaveLength(2);
  });

  it('while a write is pending, every switch and the reset button are disabled and a click has no effect', async () => {
    let resolvePut!: (r: Response) => void;
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      if (init?.method === 'PUT') {
        return new Promise<Response>((r) => {
          resolvePut = r;
        });
      }
      return Promise.resolve(
        jsonResponse(
          makeResponse({ experiments: [makeEntry({ override: false, enabled: false })] })
        )
      );
    });
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    await activate(element);

    const sw = query(element, 'sl-switch') as HTMLElement;
    const resetButton = queryAll(element, 'sl-button').find((b) =>
      (b.textContent ?? '').includes('Reset to default')
    ) as HTMLElement;
    expect(resetButton).toBeTruthy();

    sw.dispatchEvent(new CustomEvent('sl-change'));
    await element.updateComplete;

    expect(sw.hasAttribute('disabled')).toBe(true);
    expect(resetButton.hasAttribute('disabled')).toBe(true);
    const putCallsBefore = fetchMock.mock.calls.filter(
      (c) => (c[1] as RequestInit)?.method === 'PUT'
    ).length;
    sw.dispatchEvent(new CustomEvent('sl-change'));
    await element.updateComplete;
    const putCallsAfter = fetchMock.mock.calls.filter(
      (c) => (c[1] as RequestInit)?.method === 'PUT'
    ).length;
    expect(putCallsAfter).toBe(putCallsBefore);

    resolvePut(
      jsonResponse(
        makeResponse({ revision: 2, experiments: [makeEntry({ override: false, enabled: false })] })
      )
    );
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;
    expect(sw.hasAttribute('disabled')).toBe(false);
  });

  it('on 409 revision_conflict, reverts the switch and reloads with GET', async () => {
    let getCount = 0;
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      if (init?.method === 'PUT') {
        return Promise.resolve(
          new Response(
            JSON.stringify({ error: { code: 'revision_conflict', message: 'conflict' } }),
            {
              status: 409,
              headers: { 'Content-Type': 'application/json' },
            }
          )
        );
      }
      getCount++;
      return Promise.resolve(jsonResponse(makeResponse({ revision: getCount })));
    });
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    await activate(element);

    const sw = query(element, 'sl-switch') as HTMLElement;
    sw.dispatchEvent(new CustomEvent('sl-change'));
    await element.updateComplete;
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;

    expect(shadowText(element)).toContain('another administrator');
    expect(sw.hasAttribute('checked')).toBe(true); // reverted to enabled: true
    expect(getCount).toBeGreaterThanOrEqual(2); // initial load + reload after the 409
  });

  it('on a PUT 409 experiments_malformed, reloads into the malformed state', async () => {
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      if (init?.method === 'PUT') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              error: { code: 'experiments_malformed', message: 'unreadable, reset all' },
            }),
            { status: 409, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        jsonResponse(
          makeResponse({ malformed: true, experiments: [makeEntry({ enabled: false })] })
        )
      );
    });
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    await activate(element);

    const sw = query(element, 'sl-switch') as HTMLElement;
    sw.dispatchEvent(new CustomEvent('sl-change'));
    await element.updateComplete;
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;

    expect(shadowText(element)).toContain('unreadable');
    expect(sw.hasAttribute('disabled')).toBe(true);
  });

  it('on a non-409 write failure, reverts and reloads with GET', async () => {
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      if (init?.method === 'PUT') {
        return Promise.resolve(
          jsonResponse({ error: { code: 'internal_error', message: 'boom' } }, 500)
        );
      }
      return Promise.resolve(jsonResponse(makeResponse()));
    });
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    await activate(element);

    const sw = query(element, 'sl-switch') as HTMLElement;
    sw.dispatchEvent(new CustomEvent('sl-change'));
    await element.updateComplete;
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;

    expect(shadowText(element)).toContain('boom');
    expect(sw.hasAttribute('checked')).toBe(true);
    const getCalls = fetchMock.mock.calls.filter((c) => !(c[1] as RequestInit)?.method);
    expect(getCalls.length).toBeGreaterThanOrEqual(2); // initial load + reload after failure
  });

  it('malformed state: disables switches and offers Reset all to defaults with confirmation', async () => {
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      if (init?.method === 'DELETE') {
        expect(JSON.parse(init.body as string)).toEqual({ confirm_reset_malformed: true });
        return Promise.resolve(jsonResponse(makeResponse({ malformed: false, revision: 9 })));
      }
      return Promise.resolve(
        jsonResponse(
          makeResponse({ malformed: true, experiments: [makeEntry({ enabled: false })] })
        )
      );
    });
    vi.stubGlobal('fetch', fetchMock);

    element = await createElement();
    await activate(element);

    expect(shadowText(element)).toContain('unreadable');
    const sw = query(element, 'sl-switch') as HTMLElement;
    expect(sw.hasAttribute('disabled')).toBe(true);

    const resetButtons = queryAll(element, 'sl-button').filter((b) =>
      (b.textContent ?? '').includes('Reset all to defaults')
    );
    expect(resetButtons.length).toBeGreaterThan(0);

    (resetButtons[0] as HTMLElement).dispatchEvent(new Event('click'));
    await element.updateComplete;
    const dialog = query(element, 'sl-dialog');
    expect(dialog?.getAttribute('open')).not.toBeNull();

    const confirmButton = queryAll(
      element,
      'sl-dialog sl-button[variant="danger"]'
    )[0] as HTMLElement;
    confirmButton.dispatchEvent(new Event('click'));
    await new Promise((r) => setTimeout(r, 0));
    await element.updateComplete;

    expect(fetchMock.mock.calls.some((c) => (c[1] as RequestInit)?.method === 'DELETE')).toBe(true);
    expect(shadowText(element)).not.toContain('unreadable');
  });

  describe('filters', () => {
    function filterGroup(el: HTMLElement): (HTMLElement & { value: string }) | null {
      return query(el, '.filter-bar sl-radio-group') as (HTMLElement & { value: string }) | null;
    }

    function filterLabels(el: HTMLElement): string[] {
      return queryAll(el, '.filter-bar sl-radio-button').map((btn) =>
        (btn.textContent ?? '').replace(/\s+/g, ' ').trim()
      );
    }

    function rowNames(el: HTMLElement): string[] {
      return queryAll(el, '.row .name').map((n) => (n.textContent ?? '').trim());
    }

    async function selectFilter(el: ScionAdminExperiments, value: string): Promise<void> {
      const group = filterGroup(el)!;
      group.value = value;
      group.dispatchEvent(new CustomEvent('sl-change'));
      await el.updateComplete;
    }

    it('renders All, On, Off, and Overridden with live counts and filters rows without reloading', async () => {
      const experiments = [
        makeEntry({
          name: 'web.default_on',
          title: 'Default on',
          default: true,
          override: null,
          enabled: true,
        }),
        makeEntry({
          name: 'web.default_off',
          title: 'Default off',
          default: false,
          override: null,
          enabled: false,
        }),
        makeEntry({
          name: 'hub.overridden_on',
          title: 'Overridden on',
          default: false,
          override: true,
          enabled: true,
        }),
        makeEntry({
          name: 'hub.overridden_off',
          title: 'Overridden off',
          default: true,
          override: false,
          enabled: false,
        }),
        // Explicitly overridden to match its default — still counts as Overridden.
        makeEntry({
          name: 'hub.overridden_same_as_default',
          title: 'Overridden same as default',
          default: true,
          override: true,
          enabled: true,
        }),
      ];
      const fetchMock = vi.fn(() => Promise.resolve(jsonResponse(makeResponse({ experiments }))));
      vi.stubGlobal('fetch', fetchMock);

      element = await createElement();
      await activate(element);

      expect(filterGroup(element)?.getAttribute('label')).toBe('Filter experiments');
      expect(filterGroup(element)?.value).toBe('all');
      expect(filterLabels(element)).toEqual(['All (5)', 'On (3)', 'Off (2)', 'Overridden (3)']);
      expect(rowNames(element)).toEqual([
        'web.default_on',
        'web.default_off',
        'hub.overridden_on',
        'hub.overridden_off',
        'hub.overridden_same_as_default',
      ]);

      await selectFilter(element, 'on');
      expect(rowNames(element)).toEqual([
        'web.default_on',
        'hub.overridden_on',
        'hub.overridden_same_as_default',
      ]);

      await selectFilter(element, 'off');
      expect(rowNames(element)).toEqual(['web.default_off', 'hub.overridden_off']);

      await selectFilter(element, 'overridden');
      expect(rowNames(element)).toEqual([
        'hub.overridden_on',
        'hub.overridden_off',
        'hub.overridden_same_as_default',
      ]);

      await selectFilter(element, 'all');
      expect(rowNames(element)).toHaveLength(5);

      // Filtering is purely client-side — no extra fetches.
      expect(fetchMock).toHaveBeenCalledTimes(1);
    });

    it('shows an empty-filter message when no experiments match the active filter', async () => {
      const experiments = [
        makeEntry({
          name: 'web.only_on',
          default: true,
          override: null,
          enabled: true,
        }),
      ];
      vi.stubGlobal(
        'fetch',
        vi.fn(() => Promise.resolve(jsonResponse(makeResponse({ experiments }))))
      );

      element = await createElement();
      await activate(element);

      expect(filterLabels(element)).toEqual(['All (1)', 'On (1)', 'Off (0)', 'Overridden (0)']);

      await selectFilter(element, 'off');
      expect(rowNames(element)).toEqual([]);
      expect(shadowText(element)).toContain('No experiments are currently off.');
      expect(filterGroup(element)).not.toBeNull();

      await selectFilter(element, 'overridden');
      expect(rowNames(element)).toEqual([]);
      expect(shadowText(element)).toContain('No experiments are currently overridden.');

      // Also verify the empty "on" state.
      element.remove();
      vi.stubGlobal(
        'fetch',
        vi.fn(() =>
          Promise.resolve(
            jsonResponse(
              makeResponse({
                experiments: [
                  makeEntry({
                    name: 'web.only_off',
                    default: false,
                    override: null,
                    enabled: false,
                  }),
                ],
              })
            )
          )
        )
      );
      element = await createElement();
      await activate(element);

      await selectFilter(element, 'on');
      expect(rowNames(element)).toEqual([]);
      expect(shadowText(element)).toContain('No experiments are currently on.');
    });

    it('does not render the filter bar when no experiments are registered', async () => {
      vi.stubGlobal(
        'fetch',
        vi.fn(() => Promise.resolve(jsonResponse(makeResponse({ experiments: [] }))))
      );

      element = await createElement();
      await activate(element);

      expect(filterGroup(element)).toBeNull();
      expect(shadowText(element)).toContain('No experiments are currently registered.');
    });

    it('updates filter counts and visible rows live after resetting an override', async () => {
      const overriddenEntry = makeEntry({
        name: 'web.overridden_flag',
        title: 'Overridden flag',
        default: true,
        override: false,
        enabled: false,
      });
      const defaultEntry = makeEntry({
        name: 'web.default_flag',
        title: 'Default flag',
        default: true,
        override: null,
        enabled: true,
      });

      const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
        if (init?.method === 'PUT') {
          return Promise.resolve(
            jsonResponse(
              makeResponse({
                revision: 2,
                experiments: [{ ...overriddenEntry, override: null, enabled: true }, defaultEntry],
              })
            )
          );
        }
        return Promise.resolve(
          jsonResponse(makeResponse({ experiments: [overriddenEntry, defaultEntry] }))
        );
      });
      vi.stubGlobal('fetch', fetchMock);

      element = await createElement();
      await activate(element);

      await selectFilter(element, 'overridden');
      expect(filterLabels(element)).toEqual(['All (2)', 'On (1)', 'Off (1)', 'Overridden (1)']);
      expect(rowNames(element)).toEqual(['web.overridden_flag']);

      const resetBtn = queryAll(element, 'sl-button').find((b) =>
        (b.textContent ?? '').includes('Reset to default')
      ) as HTMLElement;
      expect(resetBtn).toBeTruthy();
      resetBtn.dispatchEvent(new Event('click'));
      await element.updateComplete;
      await new Promise((r) => setTimeout(r, 0));
      await element.updateComplete;

      expect(filterLabels(element)).toEqual(['All (2)', 'On (2)', 'Off (0)', 'Overridden (0)']);
      expect(rowNames(element)).toEqual([]);
      expect(shadowText(element)).toContain('No experiments are currently overridden.');
    });

    it('refreshes client feature flags via setServerFlags after saving an override', async () => {
      const webExp = makeEntry({
        name: 'hub.custom_default_user_role',
        title: 'Custom default user role',
        layers: ['server', 'web'],
        default: false,
        override: null,
        enabled: false,
      });
      const serverOnlyExp = makeEntry({
        name: 'hub.server_only_flag',
        title: 'Server only',
        layers: ['server'],
        default: false,
        override: null,
        enabled: true,
      });

      const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
        if (init?.method === 'PUT') {
          return Promise.resolve(
            jsonResponse(
              makeResponse({
                revision: 2,
                experiments: [{ ...webExp, override: true, enabled: true }, serverOnlyExp],
              })
            )
          );
        }
        return Promise.resolve(
          jsonResponse(makeResponse({ experiments: [webExp, serverOnlyExp] }))
        );
      });
      vi.stubGlobal('fetch', fetchMock);

      const events: Event[] = [];
      const listener = (e: Event) => events.push(e);
      window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, listener);
      try {
        element = await createElement();
        await activate(element);
        // Initial read-only load does not dispatch a flag change event.
        expect(events).toHaveLength(0);
        expect(isFeatureEnabled('hub.custom_default_user_role')).toBe(false);

        const switchEl = query(element, 'sl-switch') as HTMLElement & { checked: boolean };
        expect(switchEl).toBeTruthy();
        switchEl.checked = true;
        switchEl.dispatchEvent(new Event('sl-change'));
        await element.updateComplete;
        await new Promise((r) => setTimeout(r, 0));
        await element.updateComplete;

        expect(events).toHaveLength(1);
        expect(isFeatureEnabled('hub.custom_default_user_role')).toBe(true);
        // Server-only experiments are not written into window.__SCION_FEATURES__.
        expect(window.__SCION_FEATURES__?.['hub.server_only_flag']).toBeUndefined();
      } finally {
        window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, listener);
      }
    });
  });
});
