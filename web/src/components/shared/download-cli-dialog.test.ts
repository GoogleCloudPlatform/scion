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
import './download-cli-dialog.js';
import {
  detectLikelyPlatform,
  fetchActiveCLIManifest,
  resetActiveCLIManifestCache,
  type CLIReleaseManifest,
  type ScionDownloadCLIDialog,
} from './download-cli-dialog.js';

describe('detectLikelyPlatform', () => {
  it('detects macOS, Linux, and Windows architectures', () => {
    expect(
      detectLikelyPlatform('Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)', 'MacIntel')
    ).toBe('darwin/arm64');
    expect(detectLikelyPlatform('Mozilla/5.0 (X11; Linux x86_64)', 'Linux x86_64')).toBe(
      'linux/amd64'
    );
    expect(detectLikelyPlatform('Mozilla/5.0 (X11; Linux aarch64)', 'Linux aarch64')).toBe(
      'linux/arm64'
    );
    expect(detectLikelyPlatform('Mozilla/5.0 (Windows NT 10.0; Win64; x64)', 'Win32')).toBe(
      'windows/amd64'
    );
    expect(detectLikelyPlatform('Mozilla/5.0 (Windows NT 10.0; ARM64)', 'Win32')).toBe(
      'windows/arm64'
    );
  });
});

describe('scion-download-cli-dialog', () => {
  let el: ScionDownloadCLIDialog;

  beforeEach(() => {
    el = document.createElement('scion-download-cli-dialog') as ScionDownloadCLIDialog;
    document.body.appendChild(el);
  });

  afterEach(() => {
    el.remove();
    vi.restoreAllMocks();
  });

  it('renders available platform archives, SHA256SUMS link, and post-download hint safely', async () => {
    const manifest: CLIReleaseManifest = {
      schema_version: 1,
      hub_version: 'v0.12.0',
      version: 'v0.12.0',
      channel: 'stable',
      origin: 'github_mirror',
      checksums_url: '/api/v1/cli-releases/v0.12.0/SHA256SUMS',
      assets: {
        'linux/amd64': {
          filename: 'scion-linux-amd64.tar.gz',
          size: 20 * 1024 * 1024,
          sha256: 'a'.repeat(64),
          url: '/api/v1/cli-releases/v0.12.0/assets/linux/amd64',
        },
        'darwin/arm64': {
          filename: 'scion-darwin-arm64.tar.gz',
          size: 19 * 1024 * 1024,
          sha256: 'b'.repeat(64),
          url: '/api/v1/cli-releases/v0.12.0/assets/darwin/arm64',
        },
      },
    };

    el.manifest = manifest;
    el.open = true;
    await el.updateComplete;

    const shadow = el.shadowRoot!;
    const links = Array.from(shadow.querySelectorAll('a')).map((a) => a.getAttribute('href'));
    expect(links).toContain('/api/v1/cli-releases/v0.12.0/assets/linux/amd64');
    expect(links).toContain('/api/v1/cli-releases/v0.12.0/assets/darwin/arm64');
    expect(links).toContain('/api/v1/cli-releases/v0.12.0/SHA256SUMS');
    expect(shadow.textContent).toContain('scion config set cli.update.source hub');
  });

  it('escapes untrusted metadata safely without executing HTML', async () => {
    const manifest: CLIReleaseManifest = {
      schema_version: 1,
      hub_version: 'v0.12.0',
      version: 'v0.12.0',
      channel: '<img src=x onerror=alert(1)>',
      origin: '<script>window.__xss=1</script>',
      checksums_url: '/api/v1/cli-releases/v0.12.0/SHA256SUMS',
      assets: {
        'linux/amd64': {
          filename: '<b>evil</b>.tar.gz',
          size: 1024,
          sha256: 'c'.repeat(64),
          url: '/api/v1/cli-releases/v0.12.0/assets/linux/amd64',
        },
      },
    };

    el.manifest = manifest;
    el.open = true;
    await el.updateComplete;

    const shadow = el.shadowRoot!;
    expect(shadow.querySelector('img')).toBeNull();
    expect(shadow.querySelector('script')).toBeNull();
    expect(shadow.querySelector('b')).toBeNull();
    expect(shadow.textContent).toContain('<img src=x onerror=alert(1)>');
  });

  it('displays error state when manifest fetch fails', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(JSON.stringify({ error: { message: 'CLI release hosting is not enabled' } }), {
        status: 404,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    el.open = true;
    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('CLI release hosting is not enabled');
    });
  });

  it('ignores bubbled sl-hide events from nested controls', async () => {
    el.manifest = {
      schema_version: 1,
      hub_version: 'v0.12.0',
      version: 'v0.12.0',
      channel: 'stable',
      origin: 'github_mirror',
      checksums_url: '/api/v1/cli-releases/v0.12.0/SHA256SUMS',
      assets: {},
    };
    el.open = true;
    await el.updateComplete;

    const inner = el.shadowRoot!.querySelector('.dialog-body')!;
    inner.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(el.open).toBe(true);
  });

  it('does not memoize failed or disabled manifest responses', async () => {
    resetActiveCLIManifestCache();
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(new Response('not found', { status: 404 }))
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            schema_version: 1,
            hub_version: 'v0.12.0',
            version: 'v0.12.0',
            channel: 'stable',
            origin: 'github_mirror',
            checksums_url: '/api/v1/cli-releases/v0.12.0/SHA256SUMS',
            assets: {
              'linux/amd64': {
                filename: 'scion-linux-amd64.tar.gz',
                size: 1024,
                sha256: 'a'.repeat(64),
                url: '/api/v1/cli-releases/v0.12.0/assets/linux/amd64',
              },
            },
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );

    expect(await fetchActiveCLIManifest()).toBeNull();
    const second = await fetchActiveCLIManifest();
    expect(second?.version).toBe('v0.12.0');
    // Third call reuses the memoized non-null manifest without another fetch.
    const third = await fetchActiveCLIManifest();
    expect(third?.version).toBe('v0.12.0');
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    resetActiveCLIManifestCache();
  });
});
