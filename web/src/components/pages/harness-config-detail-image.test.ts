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
import { harnessConfigImage, type ScionPageHarnessConfigDetail } from './harness-config-detail.js';
import type { HarnessConfig } from '../../shared/types.js';

const base: HarnessConfig = {
  id: 'hc-1',
  name: 'my-config',
  slug: 'my-config',
  harness: 'claude',
  status: 'active',
  scope: 'global',
};

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const OPERATOR_CICD_NOTE =
  'Container images on this hub are built and published by operator CI/CD.';

async function mountDetailWithImageStatus(
  hasDockerfile: boolean,
  imageStatus: Record<string, unknown>
): Promise<ScionPageHarnessConfigDetail> {
  const hcPayload = {
    ...base,
    config: { image: 'my-image:latest' },
    files: hasDockerfile ? [{ path: 'Dockerfile', size: 42 }] : [{ path: 'config.yaml', size: 20 }],
  };
  vi.stubGlobal(
    'fetch',
    vi.fn((url: string) => {
      if (url.endsWith('/api/v1/harness-configs/hc-1')) {
        return Promise.resolve(jsonResponse(hcPayload));
      }
      if (url.endsWith('/api/v1/harness-configs/hc-1/image-status')) {
        return Promise.resolve(jsonResponse(imageStatus));
      }
      return Promise.resolve(jsonResponse({}));
    })
  );
  window.history.pushState({}, '', '/settings/harness-configs/hc-1');
  const el = document.createElement('scion-page-harness-config-detail');
  document.body.appendChild(el);
  await vi.waitFor(async () => {
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('.image-section .image-table')).not.toBeNull();
  });
  return el;
}

// The detail view shows the hub-built image when there is one, else the
// config.yaml image (ptone/scion#4219).
describe('harness config detail: displayed image', () => {
  it('prefers the built image', () => {
    expect(
      harnessConfigImage({ ...base, builtImage: 'reg/built:7', config: { image: 'cfg/image:1' } })
    ).toBe('reg/built:7');
  });

  it('falls back to the config.yaml image', () => {
    expect(harnessConfigImage({ ...base, config: { image: 'cfg/image:1' } })).toBe('cfg/image:1');
  });

  it('is undefined without either', () => {
    expect(harnessConfigImage(base)).toBeUndefined();
  });
});

describe('harness config detail: HA image build controls', () => {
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

  const singleBrokerStatus = {
    image: 'my-image:latest',
    registry: { image: 'reg/my-image:latest', exists: true, hash: 'sha256:aaa', checked_at: '' },
    brokers: [
      {
        broker_id: 'b1',
        broker_name: 'broker-1',
        reachable: true,
        local_long: { exists: true, hash: 'sha256:aaa' },
        resolution_source: 'local_long',
      },
    ],
  };

  it('renders Build Image button without operator CI/CD note when image_builds_disabled is absent', async () => {
    element = await mountDetailWithImageStatus(true, singleBrokerStatus);
    const buttons = Array.from(
      element.shadowRoot?.querySelectorAll('.image-actions sl-button') ?? []
    );
    expect(buttons.some((b) => b.textContent?.includes('Build Image'))).toBe(true);
    expect(element.shadowRoot?.textContent ?? '').not.toContain(OPERATOR_CICD_NOTE);
  });

  it('hides Build Image button and shows operator CI/CD note on single-broker HA hub', async () => {
    element = await mountDetailWithImageStatus(true, {
      ...singleBrokerStatus,
      image_builds_disabled: true,
    });
    const buttons = Array.from(
      element.shadowRoot?.querySelectorAll('.image-actions sl-button') ?? []
    );
    expect(buttons.some((b) => b.textContent?.includes('Build Image'))).toBe(false);
    expect(buttons.some((b) => b.textContent?.includes('Pull Latest'))).toBe(true);
    expect(element.shadowRoot?.querySelector('.proxy-info-note')?.textContent).toContain(
      OPERATOR_CICD_NOTE
    );
  });

  it('hides Build Image button and shows operator CI/CD note on multi-broker HA hub', async () => {
    element = await mountDetailWithImageStatus(true, {
      image: 'my-image:latest',
      registry: { image: 'reg/my-image:latest', exists: true, hash: 'sha256:aaa', checked_at: '' },
      brokers: [
        { broker_id: 'b1', broker_name: 'broker-1', reachable: true },
        { broker_id: 'b2', broker_name: 'broker-2', reachable: true },
      ],
      image_builds_disabled: true,
    });
    const buttons = Array.from(
      element.shadowRoot?.querySelectorAll('.image-actions sl-button') ?? []
    );
    expect(buttons.some((b) => b.textContent?.includes('Build Image'))).toBe(false);
    expect(element.shadowRoot?.textContent ?? '').toContain(OPERATOR_CICD_NOTE);
  });

  it('shows operator CI/CD note on proxy-only HA hub when Dockerfile exists', async () => {
    element = await mountDetailWithImageStatus(true, {
      image: 'my-image:latest',
      registry: { image: 'reg/my-image:latest', exists: true, hash: 'sha256:aaa', checked_at: '' },
      brokers: [],
      proxy_brokers: [{ broker_id: 'p1', broker_name: 'proxy-1', runtime: 'kubernetes' }],
      image_builds_disabled: true,
    });
    const buttons = Array.from(
      element.shadowRoot?.querySelectorAll('.image-actions sl-button') ?? []
    );
    expect(buttons.some((b) => b.textContent?.includes('Build Image'))).toBe(false);
    expect(element.shadowRoot?.textContent ?? '').toContain(OPERATOR_CICD_NOTE);
  });

  it('omits operator CI/CD note on HA hub when harness config has no Dockerfile', async () => {
    element = await mountDetailWithImageStatus(false, {
      ...singleBrokerStatus,
      image_builds_disabled: true,
    });
    const buttons = Array.from(
      element.shadowRoot?.querySelectorAll('.image-actions sl-button') ?? []
    );
    expect(buttons.some((b) => b.textContent?.includes('Build Image'))).toBe(false);
    expect(element.shadowRoot?.textContent ?? '').not.toContain(OPERATOR_CICD_NOTE);
  });
});
