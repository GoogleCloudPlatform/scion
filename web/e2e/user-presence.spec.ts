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
 * Real-hub Playwright E2E spec for Scion-wide user presence (ptone/scion#12774).
 *
 * Verifies the synthetic 3-user boundary scenario with `hub.voice_mode` disabled:
 * - user-a interacts on `/agents` (no Chat tab open).
 * - user-b (shared project member viewing Chat) sees user-a transition
 *   `active` (green dot) -> `away` (amber dot) -> opt-out `hidden` (dot cleared,
 *   indistinguishable from offline), and Chat never calls `/api/v1/chat/presence`.
 * - user-c (no shared project) receives 403 on project presence snapshot and SSE.
 */

import { test, expect } from '@playwright/test';
import { getE2EEnv } from './harness/env.js';
import { createSession } from './harness/auth.js';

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

async function putOverrides(
  baseURL: string,
  devToken: string,
  overrides: Record<string, boolean | null>,
  expectedRevision: number
): Promise<AdminExperimentsResponse> {
  const res = await fetch(`${baseURL}/api/v1/admin/experiments`, {
    method: 'PUT',
    headers: {
      Authorization: `Bearer ${devToken}`,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({
      overrides,
      expected_revision: expectedRevision,
    }),
  });
  if (!res.ok) {
    throw new Error(`PUT /api/v1/admin/experiments failed (${res.status}): ${await res.text()}`);
  }
  return (await res.json()) as AdminExperimentsResponse;
}

test.describe('Scion-wide user presence in Chat', () => {
  const env = getE2EEnv();

  test('user-a on /agents appears active then away then hidden to shared-project user-b while user-c is denied', async ({
    browser,
  }) => {
    const before = await getAdminExperiments(env.baseURL, env.devToken);
    const prevPresenceOverride =
      before.experiments.find((e) => e.name === 'hub.user_presence')?.override ?? null;
    const prevVoiceOverride =
      before.experiments.find((e) => e.name === 'hub.voice_mode')?.override ?? null;

    await putOverrides(
      env.baseURL,
      env.devToken,
      {
        'hub.user_presence': true,
        'hub.voice_mode': false,
      },
      before.revision
    );

    const unique = `${Date.now()}`;
    const slug = `presence-e2e-${unique}`;
    let projectId = '';

    const ctxA = await browser.newContext({ baseURL: env.baseURL });
    const ctxB = await browser.newContext({ baseURL: env.baseURL });
    const ctxC = await browser.newContext({ baseURL: env.baseURL });

    try {
      // Create shared project via dev token.
      const createProjRes = await fetch(`${env.baseURL}/api/v1/projects`, {
        method: 'POST',
        headers: {
          Authorization: `Bearer ${env.devToken}`,
          'Content-Type': 'application/json',
        },
        body: JSON.stringify({
          name: `Presence E2E ${unique}`,
          slug,
        }),
      });
      expect(createProjRes.status).toBe(201);
      const projBody = (await createProjRes.json()) as {
        project?: { id: string };
        id?: string;
      };
      projectId = projBody.project?.id ?? projBody.id ?? '';
      expect(projectId).toBeTruthy();

      // Create sessions for user-a, user-b, and user-c.
      const [sessA, sessB, sessC] = await Promise.all([
        createSession(env.baseURL, {
          email: `presence-a-${unique}@e2e.test`,
          role: 'member',
          displayName: 'Presence User A',
        }),
        createSession(env.baseURL, {
          email: `presence-b-${unique}@e2e.test`,
          role: 'member',
          displayName: 'Presence User B',
        }),
        createSession(env.baseURL, {
          email: `presence-c-${unique}@e2e.test`,
          role: 'member',
          displayName: 'Presence User C',
        }),
      ]);

      // Resolve built-in project-member role definition ID and add user-a and user-b
      // as members of the shared project (user-c is NOT added).
      const rolesRes = await fetch(
        `${env.baseURL}/api/v1/projects/${projectId}/members/assignable-roles`,
        {
          headers: { Authorization: `Bearer ${env.devToken}` },
        }
      );
      expect(rolesRes.ok, `failed to list assignable roles: ${rolesRes.status}`).toBe(true);
      const rolesBody = (await rolesRes.json()) as {
        items?: Array<{ id: string; name: string }>;
      };
      const memberRole = rolesBody.items?.find((r) => r.name === 'project-member');
      expect(memberRole, 'project-member role must exist').toBeTruthy();

      for (const uid of [sessA.user.id, sessB.user.id]) {
        const addMemberRes = await fetch(`${env.baseURL}/api/v1/projects/${projectId}/members`, {
          method: 'POST',
          headers: {
            Authorization: `Bearer ${env.devToken}`,
            'Content-Type': 'application/json',
          },
          body: JSON.stringify({
            roleDefinitionId: memberRole!.id,
            principalType: 'user',
            principalId: uid,
          }),
        });
        expect(addMemberRes.ok, `failed to add member ${uid}: ${addMemberRes.status}`).toBe(true);
      }

      // Apply session cookies to isolated browser contexts.
      const fs = await import('node:fs');
      const loadCookies = (p: string) =>
        (
          JSON.parse(fs.readFileSync(p, 'utf-8')) as {
            cookies: Parameters<typeof ctxA.addCookies>[0];
          }
        ).cookies;
      await Promise.all([
        ctxA.addCookies(loadCookies(sessA.storageStatePath)),
        ctxB.addCookies(loadCookies(sessB.storageStatePath)),
        ctxC.addCookies(loadCookies(sessC.storageStatePath)),
      ]);

      const pageA = await ctxA.newPage();
      const pageB = await ctxB.newPage();
      const pageC = await ctxC.newPage();

      // Track whether legacy /api/v1/chat/presence is ever called by Chat.
      let legacyChatPresenceCalls = 0;
      pageB.on('request', (req) => {
        if (req.url().includes('/api/v1/chat/presence')) {
          legacyChatPresenceCalls++;
        }
      });

      // 1. user-b opens Chat for the shared project.
      await pageB.goto(`/chat/${slug}`, { waitUntil: 'domcontentloaded' });
      const userARow = pageB.locator('.member-item', { hasText: 'Presence User A' });
      await expect(userARow).toBeVisible({ timeout: 20_000 });
      await expect(userARow.locator('.presence-dot')).toHaveCount(0);

      // 2. user-a opens /agents (NO Chat tab open) and interacts locally.
      await pageA.goto('/agents', { waitUntil: 'domcontentloaded' });
      await pageA.mouse.click(20, 20);

      // user-b receives project.<id>.presence SSE and sees green active dot for user-a.
      await expect(userARow.locator('.presence-dot.active')).toBeVisible({ timeout: 15_000 });
      expect(legacyChatPresenceCalls).toBe(0);

      // Verify Cache-Control: no-store, private on Chat members endpoint.
      const membersCheck = await pageB.evaluate(async (pid) => {
        const res = await fetch(`/api/v1/chat/spaces/${pid}/members?include=humans`);
        const body = (await res.json()) as {
          humans?: Array<{ id: string; presenceState?: string }>;
        };
        return {
          status: res.status,
          cacheControl: res.headers.get('cache-control') || '',
          humans: body.humans || [],
        };
      }, projectId);
      expect(membersCheck.status).toBe(200);
      expect(membersCheck.cacheControl).toContain('no-store');
      expect(membersCheck.cacheControl).toContain('private');
      expect(membersCheck.humans.find((h) => h.id === sessA.user.id)?.presenceState).toBe('active');

      // 3. user-c (no shared project) is denied both snapshot and SSE subscription.
      await pageC.goto('/agents', { waitUntil: 'domcontentloaded' });
      const userCCheck = await pageC.evaluate(async (pid) => {
        const snapRes = await fetch(`/api/v1/projects/${pid}/presence`);
        const sseRes = await fetch(`/events?sub=${encodeURIComponent(`project.${pid}.presence`)}`);
        return { snapStatus: snapRes.status, sseStatus: sseRes.status };
      }, projectId);
      expect(userCCheck.snapStatus).toBe(403);
      expect(userCCheck.sseStatus).toBe(403);

      // 4. user-a transitions to "away" -> user-b sees amber away dot in real time.
      const awayStatus = await pageA.evaluate(async () => {
        const clientId = localStorage.getItem('scion:sse:browser-id') || 'e2e-tab-a';
        const res = await fetch('/api/v1/presence', {
          method: 'POST',
          credentials: 'include',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ clientId, state: 'away' }),
        });
        return res.status;
      });
      expect(awayStatus).toBe(200);
      await expect(userARow.locator('.presence-dot.away')).toBeVisible({ timeout: 15_000 });

      // 5. user-a opts out to "hidden" -> user-b's indicator clears immediately and
      //    snapshot omits user-a (indistinguishable from offline).
      const optOutStatus = await pageA.evaluate(async (uid) => {
        const res = await fetch(`/api/v1/users/${uid}`, {
          method: 'PATCH',
          credentials: 'include',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ preferences: { presence: { visibility: 'hidden' } } }),
        });
        return res.status;
      }, sessA.user.id);
      expect(optOutStatus).toBe(200);

      await expect(userARow.locator('.presence-dot')).toHaveCount(0, { timeout: 15_000 });

      const afterOptOutSnap = await pageB.evaluate(async (pid) => {
        const res = await fetch(`/api/v1/projects/${pid}/presence`);
        return (await res.json()) as { presence?: Record<string, string> };
      }, projectId);
      expect(afterOptOutSnap.presence?.[sessA.user.id]).toBeUndefined();
    } finally {
      await Promise.all([ctxA.close(), ctxB.close(), ctxC.close()]);
      if (projectId) {
        await fetch(`${env.baseURL}/api/v1/projects/${projectId}`, {
          method: 'DELETE',
          headers: { Authorization: `Bearer ${env.devToken}` },
        }).catch(() => {});
      }
      const latest = await getAdminExperiments(env.baseURL, env.devToken);
      await putOverrides(
        env.baseURL,
        env.devToken,
        {
          'hub.user_presence': prevPresenceOverride,
          'hub.voice_mode': prevVoiceOverride,
        },
        latest.revision
      );
    }
  });
});
