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

/**
 * Direct load of /admin/integrations/jira (with hub.jira_integration enabled)
 * matches the integrations route and renders the Jira tab rather than 404.
 */

import { afterAll, describe, expect, it, vi } from 'vitest';
import { BOOT_WAIT, bootMainAt, json } from './__fixtures__/main-boot.js';

vi.mock('../components/pages/admin-integrations-jira.js', () => {
  if (!customElements.get('scion-admin-integrations-jira')) {
    customElements.define('scion-admin-integrations-jira', class extends HTMLElement {});
  }
  return {};
});

describe('main.ts /admin/integrations/jira direct route', () => {
  afterAll(() => {
    vi.unstubAllGlobals();
  });

  it('renders the Jira tab on direct load when hub.jira_integration is on', async () => {
    await bootMainAt(
      '/admin/integrations/jira',
      (p) => {
        if (p === '/api/v1/jira') return Promise.resolve(json({ enabled: true }));
        if (p === '/api/v1/github-app') return Promise.resolve(json({}, 404));
        if (p === '/api/v1/admin/integrations') return Promise.resolve(json([]));
        if (p === '/api/v1/admin/integrations/available') return Promise.resolve(json([]));
        return undefined;
      },
      { experiments: { 'hub.jira_integration': true } }
    );

    await vi.waitFor(() => {
      const page = document.querySelector('scion-page-admin-integrations');
      expect(page).not.toBeNull();
      expect(page?.shadowRoot?.querySelector('scion-admin-integrations-jira')).not.toBeNull();
    }, BOOT_WAIT);

    expect(document.querySelector('scion-page-not-found')).toBeNull();
    expect(window.location.pathname).toBe('/admin/integrations/jira');
  }, 15_000);
});
