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
import type { ScionHashDisplay } from '../shared/hash-display.js';

const FULL_SHA = '0123456789abcdef0123456789abcdef01234567';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

async function createElement(
  sourceUrl?: string,
  sourceCommit?: string
): Promise<ScionPageHarnessConfigDetail> {
  const payload: Record<string, unknown> = {
    id: 'hc-1',
    name: 'my-config',
    slug: 'my-config',
    harness: 'claude',
    status: 'active',
    scope: 'global',
  };
  if (sourceUrl !== undefined) {
    payload.sourceUrl = sourceUrl;
  }
  if (sourceCommit !== undefined) {
    payload.sourceCommit = sourceCommit;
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

describe('harness config detail: source display', () => {
  let element: ScionPageHarnessConfigDetail | null = null;

  beforeAll(async () => {
    await import('./harness-config-detail.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('links an https source without credentials', async () => {
    element = await createElement('git+https://user:secret@github.com/acme/repo/tree/main/hc');
    const link = element.shadowRoot?.querySelector('.source-url a') as HTMLAnchorElement | null;
    expect(link?.getAttribute('href')).toBe('https://github.com/acme/repo/tree/main/hc');
    expect(element.shadowRoot?.textContent ?? '').not.toContain('secret');
  });

  // The display never shows credentials embedded in a non-https source.
  it('never shows credentials embedded in a non-https source', async () => {
    element = await createElement(':s3,access_key_id=AKIA,secret_access_key=secret:bucket/hc');
    const text = element.shadowRoot?.querySelector('.source-url')?.textContent ?? '';
    expect(text).toContain('non-web source');
    expect(element.shadowRoot?.textContent ?? '').not.toContain('secret');
    expect(element.shadowRoot?.querySelector('.source-url a')).toBeNull();
  });

  it('renders short SHA with GitHub tree link and full SHA on hash-display', async () => {
    element = await createElement(
      'https://github.com/acme/repo/tree/main/.scion/harness-configs/my-config',
      FULL_SHA
    );
    const meta = element.shadowRoot?.querySelector('.source-commit-meta');
    expect(meta).not.toBeNull();
    const display = meta!.querySelector<ScionHashDisplay>('scion-hash-display');
    expect(display).not.toBeNull();
    expect(display!.hash).toBe(FULL_SHA);
    expect(display!.displayText).toBe('0123456');
    expect(display!.href).toBe(
      `https://github.com/acme/repo/tree/${FULL_SHA}/.scion/harness-configs/my-config`
    );
  });

  it('renders muted hint when GitHub sourceUrl is set but sourceCommit is empty', async () => {
    element = await createElement(
      'https://github.com/acme/repo/tree/main/.scion/harness-configs/my-config'
    );
    expect(element.shadowRoot?.querySelector('.source-commit-meta')).toBeNull();
    const empty = element.shadowRoot?.querySelector('.source-commit-empty');
    expect(empty).not.toBeNull();
    expect(empty!.textContent).toContain('not recorded — refresh from source to record');
  });

  it('omits sourceCommit when neither sourceCommit nor refreshable sourceUrl is set', async () => {
    element = await createElement();
    expect(element.shadowRoot?.querySelector('.source-commit-meta')).toBeNull();
    expect(element.shadowRoot?.querySelector('.source-commit-empty')).toBeNull();
  });

  it('omits sourceCommit hint for builtin:// sources', async () => {
    element = await createElement('builtin://scion/1.0/harness-config/claude');
    expect(element.shadowRoot?.querySelector('.source-commit-meta')).toBeNull();
    expect(element.shadowRoot?.querySelector('.source-commit-empty')).toBeNull();
  });
});
