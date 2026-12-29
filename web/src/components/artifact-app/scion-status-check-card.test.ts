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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppActionContract } from '../../client/artifacts-app.js';
import {
  SCION_STATUS_CHECK_CARD_VERSION,
  matchZeroInputStatusAction,
  validateStatusCheckOutput,
  type ScionStatusCheckCardElement,
} from './kit/index.js';
import './web-status-check-adapter.js';
import type { ScionWebStatusCheckAdapter } from './web-status-check-adapter.js';

const CHECK_OWNER_ACTION: AppActionContract = {
  name: 'checkOwner',
  label: 'Check owner status',
  mode: 'request',
  input: {},
  output: {
    status: { kind: 'string' },
  },
};

function makeJsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('shared <scion-status-check-card> kit (v1.0.0)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('exports package version 1.0.0 and matches only zero-input checkOwner contracts', () => {
    expect(SCION_STATUS_CHECK_CARD_VERSION).toBe('1.0.0');
    expect(matchZeroInputStatusAction([CHECK_OWNER_ACTION])?.name).toBe('checkOwner');
    // Non-empty input must be rejected.
    expect(
      matchZeroInputStatusAction([
        {
          ...CHECK_OWNER_ACTION,
          input: { q: { kind: 'string' } },
        },
      ])
    ).toBeNull();
    // Unknown action name must be rejected.
    expect(
      matchZeroInputStatusAction([
        {
          ...CHECK_OWNER_ACTION,
          name: 'otherAction',
        },
      ])
    ).toBeNull();
    expect(validateStatusCheckOutput({ status: 'ok' }, CHECK_OWNER_ACTION.output)).toEqual([
      { key: 'status', value: 'ok' },
    ]);
    expect(validateStatusCheckOutput({ status: 42 }, CHECK_OWNER_ACTION.output)).toBeNull();
  });

  it('renders Recent checks before Run a new check, escapes strings as text, and emits semantic intents only', () => {
    const el = document.createElement('scion-status-check-card') as ScionStatusCheckCardElement;
    document.body.appendChild(el);
    expect(el.kitVersion).toBe('1.0.0');

    el.model = {
      title: '<img src=x onerror=alert(1)> Status',
      version: 2,
      owner: 'Owner Agent',
      actionLabel: 'Check owner status',
      availability: 'available',
      phase: 'idle',
      canRun: true,
      canRecover: true,
      skipConfirmationActive: false,
      reviewOpen: true,
      recentChecks: [{ key: 'row-0', label: 'Check #1', state: 'completed' }],
      recentChecksLoaded: true,
      recentChecksLoading: false,
      selectedResult: null,
    };

    const root = el.shadowRoot!;
    expect(root.querySelector('img')).toBeNull();
    expect(root.querySelector('.kit-title')?.textContent).toContain('<img src=x onerror=alert(1)>');

    const sections = Array.from(root.querySelectorAll('[data-kit-section]')).map((s) =>
      s.getAttribute('data-kit-section')
    );
    expect(sections).toEqual(['recent', 'run']);

    const events: Array<{ type: string; detail: unknown }> = [];
    for (const type of [
      'scion-check-run',
      'scion-check-cancel',
      'scion-check-confirm',
      'scion-check-restore-review',
      'scion-check-refresh',
      'scion-check-inspect',
    ]) {
      el.addEventListener(type, (ev) => {
        events.push({ type, detail: (ev as CustomEvent).detail });
      });
    }

    const cb = root.querySelector('[data-kit-skip-checkbox]') as HTMLInputElement;
    expect(cb.checked).toBe(false);
    cb.checked = true;
    cb.dispatchEvent(new Event('change'));
    (root.querySelector('[data-kit-action="confirm"]') as HTMLButtonElement).click();
    expect(events).toContainEqual({
      type: 'scion-check-confirm',
      detail: { skipConfirmation: true },
    });

    (root.querySelector('[data-kit-action="inspect"]') as HTMLButtonElement).click();
    expect(events).toContainEqual({
      type: 'scion-check-inspect',
      detail: { key: 'row-0' },
    });
  });
});

describe('<scion-web-status-check-adapter> Web integration', () => {
  const fetchMock = vi.fn();

  beforeEach(() => {
    vi.stubGlobal('fetch', fetchMock);
    fetchMock.mockReset();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
  });

  it('exercises Cancel, Confirm with skip, Run again, Restore, Refresh filtering, and Inspect without replay', async () => {
    let postCount = 0;
    const loadSurfaces: string[] = [];

    fetchMock.mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.endsWith('/app/load') && init?.method === 'POST') {
        const rawBody = typeof init.body === 'string' ? init.body : '{}';
        const body = JSON.parse(rawBody) as { surface: string };
        loadSurfaces.push(body.surface);
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            enabled: true,
            ownerDisplayName: 'Status Owner',
            ownerAvailability: 'available',
            digest: 'sha256:abc',
            binding: 'ab1.webpayload.websig',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
            actions: [CHECK_OWNER_ACTION],
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        postCount++;
        return Promise.resolve(
          makeJsonResponse(
            {
              id: `req-${postCount}`,
              seq: 1,
              state: 'queued',
              revision: 1,
              deadline: new Date(Date.now() + 60_000).toISOString(),
            },
            202
          )
        );
      }
      if (url.includes('/app/requests?version=1')) {
        return Promise.resolve(
          makeJsonResponse({
            requests: [
              {
                id: 'req-other',
                seq: 1,
                action: 'otherAction',
                state: 'completed',
                revision: 2,
                createdAt: '2026-12-25T20:03:00Z',
                deadline: '2026-12-25T20:05:00Z',
              },
              {
                id: 'req-2',
                seq: 1,
                action: 'checkOwner',
                state: 'completed',
                revision: 2,
                createdAt: '2026-12-25T20:02:00Z',
                deadline: '2026-12-25T20:05:00Z',
              },
              {
                id: 'req-1',
                seq: 1,
                action: 'checkOwner',
                state: 'completed',
                revision: 2,
                createdAt: '2026-12-25T20:01:00Z',
                deadline: '2026-12-25T20:05:00Z',
              },
            ],
          })
        );
      }
      if (url.includes('/app/requests/req-1/wait')) {
        return Promise.resolve(
          makeJsonResponse({
            id: 'req-1',
            seq: 1,
            action: 'checkOwner',
            state: 'completed',
            revision: 2,
            createdAt: '2026-12-25T20:01:00Z',
            deadline: '2026-12-25T20:05:00Z',
            result: { status: 'older-result' },
          })
        );
      }
      if (url.includes('/app/requests/req-2/wait')) {
        return Promise.resolve(
          makeJsonResponse({
            id: 'req-2',
            seq: 1,
            action: 'checkOwner',
            state: 'completed',
            revision: 2,
            createdAt: '2026-12-25T20:02:00Z',
            deadline: '2026-12-25T20:05:00Z',
            result: { status: 'newer-result' },
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    });

    const adapter = document.createElement(
      'scion-web-status-check-adapter'
    ) as ScionWebStatusCheckAdapter;
    adapter.artifactId = 'art-1';
    adapter.artifactTitle = 'Owner Status';
    adapter.viewedSeq = 1;
    adapter.isCurrentVersion = true;
    adapter.ownerDisplayName = 'Status Owner';
    adapter.ownerAvailability = 'available';
    adapter.actions = [CHECK_OWNER_ACTION];
    adapter.appEnabled = true;
    document.body.appendChild(adapter);
    await adapter.updateComplete;

    await vi.waitFor(() => {
      const card = adapter.shadowRoot!.querySelector(
        'scion-status-check-card'
      ) as ScionStatusCheckCardElement;
      const runBtn = card.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement;
      expect(runBtn.disabled).toBe(false);
    });
    expect(loadSurfaces).toEqual(['web']);

    const card = adapter.shadowRoot!.querySelector(
      'scion-status-check-card'
    ) as ScionStatusCheckCardElement;

    // 1. Cancel with skip checked sends 0 POSTs and discards draft.
    (card.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement).click();
    const cb1 = card.shadowRoot!.querySelector('[data-kit-skip-checkbox]') as HTMLInputElement;
    cb1.checked = true;
    cb1.dispatchEvent(new Event('change'));
    (card.shadowRoot!.querySelector('[data-kit-action="cancel"]') as HTMLButtonElement).click();
    expect(postCount).toBe(0);

    // 2. Confirm with skip checked -> 1st POST + activates Confirmation off.
    (card.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement).click();
    const cb2 = card.shadowRoot!.querySelector('[data-kit-skip-checkbox]') as HTMLInputElement;
    expect(cb2.checked).toBe(false);
    cb2.checked = true;
    cb2.dispatchEvent(new Event('change'));
    (card.shadowRoot!.querySelector('[data-kit-action="confirm"]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(postCount).toBe(1);
      expect(card.shadowRoot!.querySelector('[data-kit-skip-indicator]')).not.toBeNull();
    });

    // 3. Run again while skip active -> 2nd POST directly.
    (card.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(postCount).toBe(2);
      const runBtn = card.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement;
      expect(runBtn.disabled).toBe(false);
    });

    // 4. Restore confirmation -> next Run reopens review.
    (
      card.shadowRoot!.querySelector('[data-kit-action="restore-review"]') as HTMLButtonElement
    ).click();
    expect(card.shadowRoot!.querySelector('[data-kit-skip-indicator]')).toBeNull();
    (card.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement).click();
    expect(card.shadowRoot!.querySelector('[data-kit-review]')).not.toBeNull();
    (card.shadowRoot!.querySelector('[data-kit-action="cancel"]') as HTMLButtonElement).click();

    // 5. Refresh filters out otherAction and shows 2 checkOwner rows; Inspect older then newer.
    (card.shadowRoot!.querySelector('[data-kit-action="refresh"]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(card.shadowRoot!.querySelectorAll('[data-kit-action="inspect"]').length).toBe(2);
    });

    const inspectBtns = card.shadowRoot!.querySelectorAll(
      '[data-kit-action="inspect"]'
    ) as NodeListOf<HTMLButtonElement>;
    inspectBtns[1].click();
    await vi.waitFor(() => {
      expect(card.shadowRoot!.querySelector('.field-val')?.textContent).toBe('older-result');
    });
    inspectBtns[0].click();
    await vi.waitFor(() => {
      expect(card.shadowRoot!.querySelector('.field-val')?.textContent).toBe('newer-result');
    });
    expect(postCount).toBe(2);
  });

  it('preserves normalized confirmation in matchZeroInputStatusAction and enforces none / always policies', async () => {
    // 1. matchZeroInputStatusAction normalization (fail-closed on unknown values).
    expect(matchZeroInputStatusAction([CHECK_OWNER_ACTION])?.confirmation).toBe('default');
    expect(
      matchZeroInputStatusAction([{ ...CHECK_OWNER_ACTION, confirmation: 'none' }])?.confirmation
    ).toBe('none');
    expect(
      matchZeroInputStatusAction([{ ...CHECK_OWNER_ACTION, confirmation: 'always' }])?.confirmation
    ).toBe('always');
    expect(
      matchZeroInputStatusAction([
        {
          ...CHECK_OWNER_ACTION,
          confirmation: 'bogus' as unknown as AppActionContract['confirmation'],
        },
      ])?.confirmation
    ).toBe('always');

    // 2. Card hides skip checkbox and emits skipConfirmation: false when allowSkipConfirmation is false.
    const el = document.createElement('scion-status-check-card') as ScionStatusCheckCardElement;
    document.body.appendChild(el);
    el.model = {
      title: 'Always Confirm Status',
      version: 1,
      owner: 'Owner Agent',
      actionLabel: 'Check owner status',
      availability: 'available',
      phase: 'review',
      canRun: true,
      canRecover: true,
      allowSkipConfirmation: false,
      skipConfirmationActive: true,
      reviewOpen: true,
      recentChecks: [],
      recentChecksLoaded: false,
      recentChecksLoading: false,
      selectedResult: null,
    };
    expect(el.shadowRoot!.querySelector('[data-kit-skip-checkbox]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-kit-skip-indicator]')).toBeNull();
    const confirmDetails: unknown[] = [];
    el.addEventListener('scion-check-confirm', (ev) => {
      confirmDetails.push((ev as CustomEvent).detail);
    });
    (el.shadowRoot!.querySelector('[data-kit-action="confirm"]') as HTMLButtonElement).click();
    expect(confirmDetails).toEqual([{ skipConfirmation: false }]);
    el.remove();

    // 3. Web adapter enforces confirmation: 'none' (immediate run, no skip banner) and 'always' (no skip checkbox, rejects skipConfirmation: true).
    let postCount = 0;
    fetchMock.mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.endsWith('/app/load') && init?.method === 'POST') {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            enabled: true,
            ownerDisplayName: 'Status Owner',
            ownerAvailability: 'available',
            digest: 'sha256:abc',
            binding: 'ab1.webpayload.websig',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
            actions: [CHECK_OWNER_ACTION],
          })
        );
      }
      if (url.endsWith('/app/requests') && init?.method === 'POST') {
        postCount++;
        return Promise.resolve(
          makeJsonResponse(
            {
              id: `req-${postCount}`,
              seq: 1,
              state: 'queued',
              revision: 1,
              deadline: new Date(Date.now() + 60_000).toISOString(),
            },
            202
          )
        );
      }
      if (url.includes('/wait')) {
        return Promise.resolve(
          makeJsonResponse({
            id: `req-${postCount}`,
            seq: 1,
            action: 'checkOwner',
            state: 'completed',
            revision: 2,
            createdAt: '2026-12-25T20:01:00Z',
            deadline: '2026-12-25T20:05:00Z',
            result: { status: 'ok' },
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    });

    const noneAdapter = document.createElement(
      'scion-web-status-check-adapter'
    ) as ScionWebStatusCheckAdapter;
    noneAdapter.artifactId = 'art-none';
    noneAdapter.artifactTitle = 'Prompt-free Status';
    noneAdapter.viewedSeq = 1;
    noneAdapter.isCurrentVersion = true;
    noneAdapter.ownerDisplayName = 'Status Owner';
    noneAdapter.ownerAvailability = 'available';
    noneAdapter.actions = [{ ...CHECK_OWNER_ACTION, confirmation: 'none' }];
    noneAdapter.appEnabled = true;
    document.body.appendChild(noneAdapter);
    await noneAdapter.updateComplete;

    await vi.waitFor(() => {
      const c = noneAdapter.shadowRoot!.querySelector(
        'scion-status-check-card'
      ) as ScionStatusCheckCardElement;
      const btn = c.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement;
      expect(btn.disabled).toBe(false);
    });
    const noneCard = noneAdapter.shadowRoot!.querySelector(
      'scion-status-check-card'
    ) as ScionStatusCheckCardElement;
    (noneCard.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(postCount).toBe(1);
    });
    expect(noneCard.shadowRoot!.querySelector('[data-kit-review]')).toBeNull();
    expect(noneCard.shadowRoot!.querySelector('[data-kit-skip-indicator]')).toBeNull();
    noneAdapter.remove();

    const alwaysAdapter = document.createElement(
      'scion-web-status-check-adapter'
    ) as ScionWebStatusCheckAdapter;
    alwaysAdapter.artifactId = 'art-always';
    alwaysAdapter.artifactTitle = 'Always-confirm Status';
    alwaysAdapter.viewedSeq = 1;
    alwaysAdapter.isCurrentVersion = true;
    alwaysAdapter.ownerDisplayName = 'Status Owner';
    alwaysAdapter.ownerAvailability = 'available';
    alwaysAdapter.actions = [{ ...CHECK_OWNER_ACTION, confirmation: 'always' }];
    alwaysAdapter.appEnabled = true;
    document.body.appendChild(alwaysAdapter);
    await alwaysAdapter.updateComplete;

    await vi.waitFor(() => {
      const c = alwaysAdapter.shadowRoot!.querySelector(
        'scion-status-check-card'
      ) as ScionStatusCheckCardElement;
      const btn = c.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement;
      expect(btn.disabled).toBe(false);
    });
    const alwaysCard = alwaysAdapter.shadowRoot!.querySelector(
      'scion-status-check-card'
    ) as ScionStatusCheckCardElement;
    (alwaysCard.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement).click();
    expect(alwaysCard.shadowRoot!.querySelector('[data-kit-review]')).not.toBeNull();
    expect(alwaysCard.shadowRoot!.querySelector('[data-kit-skip-checkbox]')).toBeNull();

    // Even if a synthetic event sends skipConfirmation: true, adapter ignores it.
    alwaysCard.dispatchEvent(
      new CustomEvent('scion-check-confirm', {
        detail: { skipConfirmation: true },
        bubbles: true,
        composed: true,
      })
    );
    await vi.waitFor(() => {
      expect(postCount).toBe(2);
      const btn = alwaysCard.shadowRoot!.querySelector(
        '[data-kit-action="run"]'
      ) as HTMLButtonElement;
      expect(btn.disabled).toBe(false);
    });
    expect(alwaysCard.shadowRoot!.querySelector('[data-kit-skip-indicator]')).toBeNull();

    // Next Run still opens the review box.
    (alwaysCard.shadowRoot!.querySelector('[data-kit-action="run"]') as HTMLButtonElement).click();
    expect(alwaysCard.shadowRoot!.querySelector('[data-kit-review]')).not.toBeNull();
  });
});
