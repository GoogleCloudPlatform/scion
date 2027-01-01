// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/**
 * Connect an MCP client E2E spec (ptone/scion#13396).
 *
 * Covers both disabled and enabled states of `hub.mcp_server` against the real
 * Hub (independent of the experiment's compiled default), verifying:
 * - Disabled state: nav entry hidden, /profile/connected-apps shows disabled
 *   explanation with no connection steps or secrets, and Admin Server Config
 *   clearly shows MCP Server as disabled with where to enable it.
 * - Enabled state: nav entry visible, /profile/connected-apps shows "Connect an
 *   MCP client", Admin Server Config shows enabled state and controls, and when
 *   a public MCP endpoint + OAuth are configured, endpoint, auth method, and
 *   copyable client setup steps render with no secrets.
 */

import { test, expect } from '@playwright/test';
import { getE2EEnv } from './harness/env.js';

interface AdminExperimentEntry {
  name: string;
  override: boolean | null;
  enabled: boolean;
}

interface AdminExperimentsResponse {
  revision: number;
  experiments: AdminExperimentEntry[];
}

async function getAdminExperiments(
  baseURL: string,
  devToken: string
): Promise<AdminExperimentsResponse> {
  const res = await fetch(`${baseURL}/api/v1/admin/experiments`, {
    headers: { Authorization: `Bearer ${devToken}` },
  });
  if (!res.ok) {
    throw new Error(`GET /api/v1/admin/experiments failed (${res.status}): ${await res.text()}`);
  }
  return (await res.json()) as AdminExperimentsResponse;
}

async function setExperimentOverrides(
  baseURL: string,
  devToken: string,
  overrides: Record<string, boolean | null>
): Promise<AdminExperimentsResponse> {
  const current = await getAdminExperiments(baseURL, devToken);
  const res = await fetch(`${baseURL}/api/v1/admin/experiments`, {
    method: 'PUT',
    headers: {
      Authorization: `Bearer ${devToken}`,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({
      overrides,
      expected_revision: current.revision,
    }),
  });
  if (!res.ok) {
    throw new Error(`PUT /api/v1/admin/experiments failed (${res.status}): ${await res.text()}`);
  }
  return (await res.json()) as AdminExperimentsResponse;
}

test.describe('Connect an MCP client', () => {
  const env = getE2EEnv();
  test.use({ storageState: env.adminStorageState, baseURL: env.baseURL });

  test('covers disabled and enabled MCP server states in Connected Apps and Admin Server Config', async ({
    page,
  }) => {
    const initial = await getAdminExperiments(env.baseURL, env.devToken);
    const origServerOverride =
      initial.experiments.find((e) => e.name === 'hub.mcp_server')?.override ?? null;
    const origOAuthOverride =
      initial.experiments.find((e) => e.name === 'hub.mcp_oauth')?.override ?? null;

    try {
      // 1. Disabled state: hub.mcp_server = false
      await setExperimentOverrides(env.baseURL, env.devToken, {
        'hub.mcp_server': false,
        'hub.mcp_oauth': false,
      });

      await page.goto('/profile/connected-apps', { waitUntil: 'domcontentloaded' });

      const disabledState = page.locator('[data-mcp-disabled-state]');
      await expect(disabledState).toBeVisible();
      await expect(disabledState).toContainText('MCP Server is Disabled');
      await expect(page.locator('[data-mcp-connect-section]')).toHaveCount(0);
      await expect(page.locator('[data-connected-mcp-apps-nav-item]')).toHaveCount(0);

      // No secrets rendered in disabled state
      const disabledText =
        (await page.locator('scion-page-profile-connected-apps').textContent()) || '';
      expect(disabledText).not.toMatch(/scion_(pat|oat|ort|dev)_/);

      // Admin Server Config clearly shows MCP Server as disabled + link to Experiments
      await page.goto('/admin/server-config', { waitUntil: 'domcontentloaded' });
      const mcpSectionDisabled = page.locator('[data-section-id="hub.mcp"]');
      await expect(mcpSectionDisabled).toBeVisible();
      const statusSummaryDisabled = mcpSectionDisabled.locator('[data-mcp-status-summary]');
      await expect(statusSummaryDisabled).toContainText('MCP Server: Disabled');
      await expect(
        statusSummaryDisabled.locator('a[href="/admin/operations-settings"]')
      ).toBeVisible();
      await expect(mcpSectionDisabled.locator('[data-mcp-field="enabled"]')).toHaveCount(0);

      // 2. Enabled state (real Hub, OAuth off, public_url unset): hub.mcp_server = true
      await setExperimentOverrides(env.baseURL, env.devToken, {
        'hub.mcp_server': true,
        'hub.mcp_oauth': false,
      });

      await page.goto('/profile/connected-apps', { waitUntil: 'domcontentloaded' });

      const connectSection = page.locator('[data-mcp-connect-section]');
      await expect(connectSection).toBeVisible();
      await expect(connectSection).toContainText('Connect an MCP client');
      await expect(page.locator('[data-mcp-disabled-state]')).toHaveCount(0);
      // Nav entry is present when MCP server is enabled
      await expect(page.locator('[data-connected-mcp-apps-nav-item]').first()).toBeAttached();
      // Never fabricates an endpoint when server.mcp.public_url is unset
      await expect(page.locator('[data-mcp-endpoint-unset]')).toBeVisible();
      await expect(page.locator('[data-mcp-auth-oauth-disabled-badge]')).toBeVisible();

      // Admin Server Config shows MCP Server as enabled with controls
      await page.goto('/admin/server-config', { waitUntil: 'domcontentloaded' });
      const mcpSectionEnabled = page.locator('[data-section-id="hub.mcp"]');
      await expect(mcpSectionEnabled).toBeVisible();
      await expect(mcpSectionEnabled.locator('[data-mcp-status-summary]')).toContainText(
        'MCP Server: Enabled'
      );
      await expect(mcpSectionEnabled.locator('[data-mcp-field="enabled"]')).toBeVisible();
      await expect(mcpSectionEnabled.locator('[data-mcp-field="public_url"]')).toBeVisible();

      // 3. Enabled state with configured public endpoint and OAuth 2.1 enabled
      await page.route('**/api/v1/mcp/connection-info', async (route) => {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            enabled: true,
            oauth_enabled: true,
            endpoint: 'https://mcp.example.com/mcp',
            listener_enabled: true,
          }),
        });
      });
      await page.route('**/api/v1/users/me/oauth-grants', async (route) => {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ grants: [] }),
        });
      });

      await page.goto('/profile/connected-apps', { waitUntil: 'domcontentloaded' });
      await expect(page.locator('[data-mcp-endpoint-url]')).toHaveText(
        'https://mcp.example.com/mcp'
      );
      await expect(page.locator('[data-copy-mcp="endpoint"]')).toBeVisible();
      await expect(page.locator('[data-mcp-auth-oauth-badge]')).toContainText('OAuth 2.1');
      await expect(page.locator('[data-mcp-snippet="claude-code"]')).toContainText(
        'claude mcp add --transport http scion https://mcp.example.com/mcp'
      );

      // Switch to OpenCode tab and confirm copyable config snippet renders
      await page.locator('sl-tab[panel="opencode"]').click();
      await expect(page.locator('[data-mcp-snippet="opencode"]')).toContainText(
        'https://mcp.example.com/mcp'
      );

      // Confirm no secrets are displayed anywhere
      const enabledText =
        (await page.locator('scion-page-profile-connected-apps').textContent()) || '';
      expect(enabledText).not.toMatch(/scion_(pat|oat|ort|dev)_/);
    } finally {
      await setExperimentOverrides(env.baseURL, env.devToken, {
        'hub.mcp_server': origServerOverride,
        'hub.mcp_oauth': origOAuthOverride,
      });
    }
  });
});
