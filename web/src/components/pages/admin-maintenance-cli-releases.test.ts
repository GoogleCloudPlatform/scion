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

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

import './admin-maintenance-cli-releases.js';
import type {
  CLIReleasesAdminStatus,
  ScionAdminCLIReleases,
} from './admin-maintenance-cli-releases.js';

function makeStatus(overrides: Partial<CLIReleasesAdminStatus> = {}): CLIReleasesAdminStatus {
  return {
    config: {
      enabled: true,
      mode: 'match_hub',
      auto_mirror: true,
      retained_releases: 3,
    },
    config_revision: 4,
    hub_version: 'v0.12.0',
    active_tag: 'v0.12.0',
    catalog_revision: 2,
    releases: {
      'v0.12.0': {
        tag: 'v0.12.0',
        channel: 'stable',
        origin: 'github_mirror',
        assets: {
          'linux/amd64': {
            filename: 'scion-linux-amd64.tar.gz',
            size: 12345678,
            sha256: 'a'.repeat(64),
            storage_key: 'cli-releases/v0.12.0/scion-linux-amd64.tar.gz',
          },
        },
      },
    },
    ...overrides,
  };
}

describe('scion-admin-cli-releases', () => {
  let el: ScionAdminCLIReleases;

  afterEach(() => {
    el?.remove();
    vi.restoreAllMocks();
  });

  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it('loads and renders config, active tag, and catalog table', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(JSON.stringify(makeStatus()), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    el = document.createElement('scion-admin-cli-releases') as ScionAdminCLIReleases;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('v0.12.0');
      expect(el.shadowRoot?.textContent).toContain('github_mirror');
      expect(el.shadowRoot?.textContent).toContain('linux/amd64');
    });
  });

  it('safely renders untrusted strings in catalog without injecting HTML', async () => {
    const status = makeStatus({
      releases: {
        'v0.12.0': {
          tag: 'v0.12.0',
          origin: '<img src=x onerror=alert(1)>',
          assets: {
            'linux/amd64': {
              filename: '<script>window.__xss=1</script>',
              size: 512,
              sha256: 'd'.repeat(64),
              storage_key: 'cli-releases/v0.12.0/scion-linux-amd64.tar.gz',
            },
          },
        },
      },
    });
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(JSON.stringify(status), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    el = document.createElement('scion-admin-cli-releases') as ScionAdminCLIReleases;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('<img src=x onerror=alert(1)>');
    });
    expect(el.shadowRoot?.querySelector('img')).toBeNull();
    expect(el.shadowRoot?.querySelector('script')).toBeNull();
  });

  it('submits PUT config with expected_revision and POST mirror requests', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(
        new Response(JSON.stringify(makeStatus()), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ config: makeStatus().config, config_revision: 5 }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify(makeStatus({ config_revision: 5 })), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify(makeStatus().releases['v0.12.0']), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify(makeStatus({ config_revision: 5 })), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );

    el = document.createElement('scion-admin-cli-releases') as ScionAdminCLIReleases;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Save Configuration');
    });

    const buttons = Array.from(el.shadowRoot!.querySelectorAll('sl-button'));
    const saveBtn = buttons.find((b) => b.textContent?.includes('Save Configuration'))!;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/admin/maintenance/cli-releases/config',
        expect.objectContaining({ method: 'PUT' })
      );
    });
    const putCall = fetchSpy.mock.calls.find(
      ([url]) => url === '/api/v1/admin/maintenance/cli-releases/config'
    )!;
    expect(JSON.parse(putCall[1]?.body as string)).toMatchObject({
      enabled: true,
      mode: 'match_hub',
      expected_revision: 4,
    });

    const mirrorBtn = buttons.find((b) => b.textContent?.includes('Mirror Release'))!;
    mirrorBtn.click();

    await vi.waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/admin/maintenance/cli-releases/mirror',
        expect.objectContaining({ method: 'POST' })
      );
    });
    await vi.waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledTimes(5);
    });
  });

  it('displays error banner on API failure', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(JSON.stringify({ error: { message: 'Forbidden' } }), {
        status: 403,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    el = document.createElement('scion-admin-cli-releases') as ScionAdminCLIReleases;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Forbidden');
    });
  });
});
