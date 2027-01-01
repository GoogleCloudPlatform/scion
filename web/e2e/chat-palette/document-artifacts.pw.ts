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
 * Real-browser verification for artifacts in the chat quick switcher's
 * Documents group: lazy fetch on open, distinguishing secondary line,
 * interleaved recency + equal-tier artifact preference ranking, selection
 * navigation to the artifact route, silent degradation on fetch failure,
 * and desktop + phone (320/375/390) bounding-box/computed-style checks.
 */

import { test, expect, type Page } from '@playwright/test';
import {
  setupApiMocks,
  SPACE_ALPHA,
  THREAD_ALPHA,
  AGENT_WITH_DM,
  SELF_USER_ID,
  DOC_TEXT_FILE,
  type PaletteFixtureOverrides,
  type TrackedRequest,
} from './mock-api.js';

const DM_KEY = `dm:agent:${AGENT_WITH_DM.id}:user:${SELF_USER_ID}`;
const DM_ROUTE = `/chat/dm/${encodeURIComponent(DM_KEY)}`;

async function gotoChat(
  page: Page,
  overrides: PaletteFixtureOverrides = {},
  route: string = DM_ROUTE
): Promise<TrackedRequest[]> {
  const requests = await setupApiMocks(page, overrides);
  await page.goto(`/e2e/chat-palette/fixture.html?route=${encodeURIComponent(route)}`, {
    waitUntil: 'domcontentloaded',
  });
  await page.waitForFunction(() => !!document.querySelector('scion-page-chat'));
  return requests;
}

async function seedPathDocs(
  page: Page,
  docs: Array<{
    name: string;
    containerPath: string;
    filePath: string;
    sentAt: string;
    projectId?: string;
    projectName?: string;
  }>
): Promise<void> {
  await page.evaluate(
    (items) =>
      window.chatPaletteFixture.seedRecentFiles(
        items.map((d) => ({
          name: d.name,
          sentAt: d.sentAt,
          ...(d.projectId ? { projectId: d.projectId } : {}),
          ...(d.projectName ? { projectName: d.projectName } : {}),
          target: {
            kind: 'path' as const,
            projectId: d.projectId ?? 'project-alpha',
            containerPath: d.containerPath,
            location: { kind: 'workspace' as const, filePath: d.filePath },
          },
        }))
      ),
    docs
  );
}

function paletteInput(page: Page) {
  return page.locator('scion-quick-palette #palette-query-input');
}

function paletteDialog(page: Page) {
  return page.locator('scion-quick-palette sl-dialog[label="Quick switcher"]');
}

function documentOptions(page: Page) {
  return page.locator(
    'scion-quick-palette [aria-labelledby="palette-heading-documents"] .palette-option'
  );
}

test('typing an artifact name shows it under Documents with a distinguishing secondary line, and selecting it opens the artifact', async ({
  page,
}) => {
  const requests = await gotoChat(page, {
    spaces: [SPACE_ALPHA],
    artifacts: [
      {
        id: 'art-release-plan',
        title: 'Release Plan',
        key: 'release-plan',
        scopeRef: SPACE_ALPHA.projectId,
        updatedAt: '2026-09-29T12:00:00Z',
      },
    ],
  });

  // Artifacts must not be fetched eagerly on cold chat startup.
  await page.waitForTimeout(150);
  expect(requests.some((r) => new URL(r.url).pathname === '/api/v1/artifacts')).toBe(false);

  await page.keyboard.press('Control+k');
  await expect(paletteDialog(page)).toBeVisible();
  await paletteInput(page).fill('Release Plan');

  const options = documentOptions(page);
  await expect(options).toHaveCount(1);
  await expect(options.first().locator('.palette-label-row')).toHaveText('Release Plan');
  await expect(options.first().locator('.palette-secondary')).toHaveText('Alpha — Artifact');

  await page.keyboard.press('Enter');
  await expect(paletteDialog(page)).toBeHidden();
  await expect
    .poll(() => page.evaluate(() => window.location.pathname))
    .toBe(`/projects/${SPACE_ALPHA.projectId}/artifacts/art-release-plan`);
});

test('ranks recent artifacts above older ones, outranks equal-tier paths, keeps stronger paths ahead, and interleaves in one list', async ({
  page,
}) => {
  await gotoChat(page, {
    spaces: [SPACE_ALPHA],
    artifacts: [
      {
        id: 'art-sub',
        title: 'api-spec-notes',
        scopeRef: SPACE_ALPHA.projectId,
        updatedAt: '2026-09-30T12:00:00Z',
      },
      {
        id: 'art-old',
        title: 'spec-v1',
        scopeRef: SPACE_ALPHA.projectId,
        updatedAt: '2026-09-20T12:00:00Z',
      },
      {
        id: 'art-new',
        title: 'spec-v2',
        scopeRef: SPACE_ALPHA.projectId,
        updatedAt: '2026-09-29T12:00:00Z',
      },
    ],
  });

  await seedPathDocs(page, [
    {
      name: 'spec',
      containerPath: '/workspace/spec',
      filePath: 'spec',
      sentAt: '2026-09-10T12:00:00Z',
      projectId: SPACE_ALPHA.projectId,
      projectName: SPACE_ALPHA.projectName,
    },
    {
      name: 'spec-draft.md',
      containerPath: '/workspace/spec-draft.md',
      filePath: 'spec-draft.md',
      sentAt: '2026-09-30T11:00:00Z',
      projectId: SPACE_ALPHA.projectId,
      projectName: SPACE_ALPHA.projectName,
    },
    {
      name: 'old-spec.md',
      containerPath: '/workspace/old-spec.md',
      filePath: 'old-spec.md',
      sentAt: '2026-09-30T10:00:00Z',
      projectId: SPACE_ALPHA.projectId,
      projectName: SPACE_ALPHA.projectName,
    },
  ]);

  await page.keyboard.press('Control+k');
  await expect(paletteDialog(page)).toBeVisible();
  await paletteInput(page).fill('spec');

  const labels = documentOptions(page).locator('.palette-label-row');
  await expect(labels).toHaveText([
    'spec',
    'spec-v2',
    'spec-v1',
    'spec-draft.md',
    'api-spec-notes',
    'old-spec.md',
  ]);

  // Verify artifact and path secondary lines are visually distinct in the same list.
  const secondaries = documentOptions(page).locator('.palette-secondary');
  await expect(secondaries).toHaveText([
    'Alpha — /workspace/spec',
    'Alpha — Artifact',
    'Alpha — Artifact',
    'Alpha — /workspace/spec-draft.md',
    'Alpha — Artifact',
    'Alpha — /workspace/old-spec.md',
  ]);
});

test('degrades silently when /api/v1/artifacts fails without blocking other groups or path documents', async ({
  page,
}) => {
  await setupApiMocks(page, { spaces: [SPACE_ALPHA] });
  await page.route('**/api/v1/artifacts*', (route) =>
    route.fulfill({
      status: 503,
      json: { error: { code: 'unavailable', message: 'artifact storage is not configured' } },
    })
  );
  await page.goto(`/e2e/chat-palette/fixture.html?route=${encodeURIComponent(DM_ROUTE)}`, {
    waitUntil: 'domcontentloaded',
  });
  await page.waitForFunction(() => !!document.querySelector('scion-page-chat'));

  await seedPathDocs(page, [
    {
      name: DOC_TEXT_FILE.name,
      containerPath: DOC_TEXT_FILE.containerPath,
      filePath: DOC_TEXT_FILE.filePath,
      sentAt: DOC_TEXT_FILE.sentAt,
      projectId: DOC_TEXT_FILE.projectId,
      projectName: DOC_TEXT_FILE.projectName,
    },
  ]);

  await page.keyboard.press('Control+k');
  await expect(paletteDialog(page)).toBeVisible();
  await expect(
    page.locator('scion-quick-palette [data-palette-group="documents"] .palette-group-error')
  ).toHaveCount(0);
  await expect(documentOptions(page).locator('.palette-label-row')).toHaveText([
    DOC_TEXT_FILE.name,
  ]);
  await expect(
    page.locator('scion-quick-palette [aria-labelledby="palette-heading-agents"] .palette-option')
  ).toHaveCount(2);
});

test('slow /api/v1/artifacts response keeps other groups usable and does not jump selection away from an active Thread', async ({
  page,
}) => {
  await setupApiMocks(page, {
    spaces: [SPACE_ALPHA],
    threadsByProjectId: { [SPACE_ALPHA.projectId]: [THREAD_ALPHA] },
  });

  let resolveArtifacts!: () => void;
  const artifactsGate = new Promise<void>((resolve) => {
    resolveArtifacts = resolve;
  });
  await page.route('**/api/v1/artifacts*', async (route) => {
    await artifactsGate;
    await route.fulfill({
      status: 200,
      json: {
        artifacts: [
          {
            id: 'art-alpha-late',
            title: 'Alpha',
            scopeRef: SPACE_ALPHA.projectId,
            updatedAt: '2026-09-30T23:59:59Z',
          },
        ],
      },
    });
  });

  await page.goto(`/e2e/chat-palette/fixture.html?route=${encodeURIComponent(DM_ROUTE)}`, {
    waitUntil: 'domcontentloaded',
  });
  await page.waitForFunction(() => !!document.querySelector('scion-page-chat'));

  await page.keyboard.press('Control+k');
  await expect(paletteDialog(page)).toBeVisible();
  await paletteInput(page).fill('Alpha');

  const activeOption = page.locator('scion-quick-palette .palette-option.active');
  await expect(activeOption).toHaveCount(1);
  const activeBefore = (await activeOption.locator('.palette-label-row').textContent())?.trim();
  expect(activeBefore).toBeTruthy();
  expect(activeBefore).not.toBe('Alpha');

  // Now resolve the slow artifacts fetch: the artifact appears in Documents,
  // but activeId must stay on the Thread/Agent already under the cursor.
  resolveArtifacts();
  await expect(documentOptions(page).locator('.palette-label-row')).toHaveText(['Alpha']);
  await expect(activeOption.locator('.palette-label-row')).toHaveText(activeBefore!);

  // Pressing Enter commits the original Thread/Agent, not the late artifact.
  await page.keyboard.press('Enter');
  await expect(paletteDialog(page)).toBeHidden();
  await expect
    .poll(() => page.evaluate(() => window.location.pathname))
    .not.toContain('/artifacts/art-alpha-late');
});

for (const vp of [
  { name: 'desktop-1280', width: 1280, height: 800, touch: false },
  { name: 'phone-320', width: 320, height: 568, touch: true },
  { name: 'phone-375', width: 375, height: 812, touch: true },
  { name: 'phone-390', width: 390, height: 844, touch: true },
]) {
  test.describe(`layout geometry (${vp.name})`, () => {
    test.use({
      viewport: { width: vp.width, height: vp.height },
      hasTouch: vp.touch,
      isMobile: vp.touch,
    });

    test(`artifact and path rows fit inside the panel without overflow at ${vp.width}px`, async ({
      page,
    }) => {
      await gotoChat(page, {
        spaces: [SPACE_ALPHA],
        artifacts: [
          {
            id: 'art-long',
            title: 'Quarterly Architecture & Reliability Review',
            scopeRef: SPACE_ALPHA.projectId,
            updatedAt: '2026-09-29T12:00:00Z',
          },
        ],
      });
      await seedPathDocs(page, [
        {
          name: 'notes.txt',
          containerPath: '/workspace/notes.txt',
          filePath: 'notes.txt',
          sentAt: '2026-09-28T12:00:00Z',
          projectId: SPACE_ALPHA.projectId,
          projectName: SPACE_ALPHA.projectName,
        },
      ]);

      await page.keyboard.press('Control+k');
      await expect(paletteDialog(page)).toBeVisible();
      await expect(documentOptions(page)).toHaveCount(2);
      // Let Shoelace's open scale transition finish before measuring boxes.
      await page.waitForTimeout(300);

      const geometry = await page.locator('scion-quick-palette').evaluate((host) => {
        const root = host.shadowRoot!;
        const panel = root
          .querySelector('sl-dialog')!
          .shadowRoot!.querySelector('[part~="panel"]')!;
        const results = root.querySelector('.palette-results')!;
        const panelRect = panel.getBoundingClientRect();
        const options = Array.from(
          root.querySelectorAll('[aria-labelledby="palette-heading-documents"] .palette-option')
        );
        return {
          panelRight: panelRect.right,
          resultsOverflowWrap: getComputedStyle(results).overflowWrap,
          rows: options.map((opt) => {
            const r = opt.getBoundingClientRect();
            const sec = opt.querySelector('.palette-secondary')!;
            const secRect = sec.getBoundingClientRect();
            return {
              left: r.left,
              right: r.right,
              height: r.height,
              secondaryText: sec.textContent?.trim() ?? '',
              secondaryHeight: secRect.height,
              secondaryRight: secRect.right,
            };
          }),
        };
      });

      expect(geometry.resultsOverflowWrap).toBe('anywhere');
      expect(geometry.rows).toHaveLength(2);
      expect(geometry.rows[0].secondaryText).toBe('Alpha — Artifact');
      expect(geometry.rows[1].secondaryText).toBe('Alpha — /workspace/notes.txt');

      for (const row of geometry.rows) {
        expect(row.secondaryHeight).toBeGreaterThan(0);
        expect(row.right).toBeLessThanOrEqual(geometry.panelRight + 1);
        expect(row.secondaryRight).toBeLessThanOrEqual(geometry.panelRight + 1);
        if (vp.touch) {
          expect(Math.round(row.height)).toBeGreaterThanOrEqual(44);
        }
      }
    });
  });
}
