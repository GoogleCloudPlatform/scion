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
import type { ScionPageHarnessConfigDetail } from './harness-config-detail.js';
import { formatInstantWithZone, setPreferredTimeZone } from '../../utils/time.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

async function createElement(updated?: string): Promise<ScionPageHarnessConfigDetail> {
  const payload: Record<string, unknown> = {
    id: 'hc-1',
    name: 'my-config',
    slug: 'my-config',
    harness: 'claude',
    status: 'active',
    scope: 'global',
  };
  if (updated !== undefined) {
    payload.updated = updated;
  }

  vi.stubGlobal(
    'fetch',
    vi.fn((url: string) => {
      if (url.endsWith('/api/v1/harness-configs/hc-1')) {
        return Promise.resolve(jsonResponse(payload));
      }
      return Promise.resolve(jsonResponse({}));
    })
  );
  window.history.pushState({}, '', '/settings/harness-configs/hc-1');
  const el = document.createElement('scion-page-harness-config-detail');
  document.body.appendChild(el);
  await vi.waitFor(async () => {
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('.resource-meta-row')).not.toBeNull();
  });
  return el;
}

describe('harness config detail: updated timestamp', () => {
  let element: ScionPageHarnessConfigDetail | null = null;

  beforeAll(async () => {
    await import('./harness-config-detail.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    setPreferredTimeZone('');
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('renders formatted relative updated timestamp with zoned tooltip when present', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(new Date('2026-12-03T12:00:00Z'));

    const updatedIso = '2026-12-03T09:00:00Z';
    element = await createElement(updatedIso);

    const updatedEl = element.shadowRoot?.querySelector('.updated-meta');
    expect(updatedEl).not.toBeNull();
    expect(updatedEl?.textContent?.trim()).toBe('Updated: 3 hours ago');
    expect(updatedEl?.getAttribute('title')).toBe(formatInstantWithZone(updatedIso));
  });

  it('omits updated timestamp when absent', async () => {
    element = await createElement(undefined);

    const updatedEl = element.shadowRoot?.querySelector('.updated-meta');
    expect(updatedEl).toBeNull();
    expect(
      element.shadowRoot?.querySelector('.resource-meta-row')?.textContent ?? ''
    ).not.toContain('Updated:');
  });

  it('omits updated timestamp for zero or unparsable timestamps', async () => {
    element = await createElement('0001-01-01T00:00:00Z');
    expect(element.shadowRoot?.querySelector('.updated-meta')).toBeNull();

    element.remove();
    element = await createElement('not-a-timestamp');
    expect(element.shadowRoot?.querySelector('.updated-meta')).toBeNull();
  });

  it('updates the timestamp tooltip when the display timezone changes', async () => {
    setPreferredTimeZone('UTC');
    const updatedIso = '2026-12-03T09:00:00Z';
    element = await createElement(updatedIso);

    const initialTitle = element.shadowRoot?.querySelector('.updated-meta')?.getAttribute('title');
    expect(initialTitle).toBe('Dec 3, 2026, 09:00 (UTC)');

    setPreferredTimeZone('Asia/Tokyo');
    await element.updateComplete;

    const nextTitle = element.shadowRoot?.querySelector('.updated-meta')?.getAttribute('title');
    expect(nextTitle).toBe('Dec 3, 2026, 18:00 (Asia/Tokyo)');
    expect(nextTitle).toBe(formatInstantWithZone(updatedIso));
  });
});
