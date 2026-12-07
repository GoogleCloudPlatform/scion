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

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';

vi.mock('../../utils/toast.js', () => ({ showToast: vi.fn() }));
vi.mock('../../client/hub-restart.js', () => ({ waitForHubRestart: vi.fn() }));

type Json = Record<string, unknown>;

function json(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function pathOf(input: string | URL | Request): string {
  const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
  return new URL(url, 'http://localhost').pathname;
}

function makeOp(
  key: string,
  title: string,
  opts: { category?: string; applicable?: boolean; status?: string } = {}
): Json {
  const res: Json = {
    id: `id-${key}`,
    key,
    title,
    description: `${title} description`,
    category: opts.category ?? 'operation',
    status: opts.status ?? 'pending',
    createdAt: '2026-12-01T00:00:00Z',
  };
  if (opts.applicable !== undefined) {
    res.applicable = opts.applicable;
  }
  return res;
}

function updateStatus(mode: 'release' | 'git' = 'release', repoConfigured = false): Json {
  return {
    current: {
      version: 'nightly-20261206',
      channel: 'nightly',
      commit: '8568836eabb4',
      buildTime: '2026-12-06T03:00:00Z',
      isGitBuild: mode === 'git',
    },
    mode: { effective: mode, repoConfigured, repoBranch: repoConfigured ? 'main' : '' },
    channel: { effective: 'nightly', configured: 'nightly', source: 'config' },
    pin: 'latest',
    installer: { strategy: 'symlink', supported: true, reason: '', migrateHint: '' },
    updatePolicy: 'notify',
    pendingUpdate: null,
    lastUpdate: null,
  };
}

type Page = HTMLElement & {
  updateComplete: Promise<unknown>;
  stopPolling(): void;
};

let el: Page | null = null;

async function settle(page: Page): Promise<void> {
  for (let i = 0; i < 6; i++) {
    await Promise.resolve();
    await page.updateComplete;
  }
}

async function mount(opts: {
  migrations?: Json[];
  operations?: Json[];
  mode?: 'release' | 'git';
  repoConfigured?: boolean;
}): Promise<Page> {
  const fetchMock = vi.fn((input: string | URL | Request) => {
    const p = pathOf(input);
    if (p === '/api/v1/admin/maintenance/operations') {
      return json({
        migrations: opts.migrations ?? [],
        operations: opts.operations ?? [],
      });
    }
    if (p === '/api/v1/admin/maintenance/update-status') {
      return json(updateStatus(opts.mode ?? 'release', opts.repoConfigured ?? false));
    }
    if (p === '/api/v1/admin/maintenance/update-available') {
      return json({ update_available: false });
    }
    if (p === '/api/v1/admin/maintenance/releases') {
      return json({
        repo: 'GoogleCloudPlatform/scion',
        fetchedAt: '2026-12-06T03:00:00Z',
        stale: false,
        channels: {
          nightly: { latest: null, releases: [] },
          preview: { latest: null, releases: [] },
          stable: { latest: null, releases: [] },
        },
      });
    }
    if (p === '/api/v1/admin/maintenance') {
      return json({ enabled: false });
    }
    return json({});
  });
  vi.stubGlobal('fetch', fetchMock);

  const page = document.createElement('scion-page-admin-maintenance') as Page;
  document.body.appendChild(page);
  await settle(page);
  return page;
}

function sectionByTitle(page: Page, heading: string): Element | null {
  const sections = Array.from(page.shadowRoot!.querySelectorAll('.section'));
  return (
    sections.find((s) => s.querySelector('.section-title')?.textContent?.trim() === heading) ?? null
  );
}

function cardTitlesIn(section: Element | null): string[] {
  if (!section) return [];
  return Array.from(section.querySelectorAll('.card .card-title')).map((n) =>
    (n.textContent ?? '').trim()
  );
}

describe('scion-page-admin-maintenance card visibility', () => {
  beforeAll(async () => {
    await import('./admin-maintenance.js');
  }, 60_000);

  beforeEach(() => {
    vi.restoreAllMocks();
  });

  afterEach(() => {
    if (el) {
      el.stopPolling?.();
      el.remove();
      el = null;
    }
    vi.unstubAllGlobals();
  });

  it('hides build-harness-config-image, retention ops, and update-binary from Routine Operations', async () => {
    el = await mount({
      operations: [
        makeOp('build-harness-config-image', 'Build Harness Config Image', { applicable: true }),
        makeOp('chat-retention-preview', 'Chat Retention Preview', { applicable: true }),
        makeOp('chat-retention-run', 'Chat Retention Run', { applicable: true }),
        makeOp('decision-retention-preview', 'Decision Retention Preview', { applicable: true }),
        makeOp('decision-retention-run', 'Decision Retention Run', { applicable: true }),
        makeOp('update-binary', 'Update Binary', { applicable: true }),
        makeOp('pull-images', 'Pull Container Images', { applicable: true }),
      ],
    });

    const opsSection = sectionByTitle(el, 'Routine Operations');
    expect(cardTitlesIn(opsSection)).toEqual(['Pull Container Images']);
  });

  it('hides automated API-only operations template-blob-gc and nfs-orphan-scan from Routine Operations', async () => {
    el = await mount({
      operations: [
        makeOp('template-blob-gc', 'Template Blob Garbage Collection', { applicable: true }),
        makeOp('nfs-orphan-scan', 'NFS Orphan Agent Directory Scan', { applicable: true }),
        makeOp('pull-images', 'Pull Container Images', { applicable: true }),
      ],
    });

    const opsSection = sectionByTitle(el, 'Routine Operations');
    expect(cardTitlesIn(opsSection)).toEqual(['Pull Container Images']);
  });

  it('shows local-workstation operations and hides GCP/shared-storage-only operations', async () => {
    el = await mount({
      migrations: [
        makeOp('secret-hub-id-migration', 'Migrate Local Secrets', {
          category: 'migration',
          applicable: false,
        }),
        makeOp('project-storage-migrate', 'Migrate Project Storage', {
          category: 'migration',
          applicable: false,
        }),
        makeOp('applied-config-env-cleanup', 'Clean Up Applied Config Env', {
          category: 'migration',
          applicable: true,
        }),
      ],
      operations: [
        makeOp('pull-images', 'Pull Container Images', { applicable: true }),
        makeOp('passthrough-translation-review', 'Passthrough Translation Review', {
          applicable: false,
        }),
      ],
    });

    expect(cardTitlesIn(sectionByTitle(el, 'Migrations'))).toEqual(['Clean Up Applied Config Env']);
    expect(cardTitlesIn(sectionByTitle(el, 'Routine Operations'))).toEqual([
      'Pull Container Images',
    ]);
  });

  it('shows hosted GCP operations and hides pull-images when hub marks them applicable', async () => {
    el = await mount({
      migrations: [
        makeOp('secret-hub-id-migration', 'Migrate Local Secrets', {
          category: 'migration',
          applicable: true,
        }),
        makeOp('project-storage-migrate', 'Migrate Project Storage', {
          category: 'migration',
          applicable: true,
        }),
      ],
      operations: [
        makeOp('pull-images', 'Pull Container Images', { applicable: false }),
        makeOp('passthrough-translation-review', 'Passthrough Translation Review', {
          applicable: true,
        }),
      ],
    });

    expect(cardTitlesIn(sectionByTitle(el, 'Migrations'))).toEqual([
      'Migrate Local Secrets',
      'Migrate Project Storage',
    ]);
    expect(cardTitlesIn(sectionByTitle(el, 'Routine Operations'))).toEqual([
      'Passthrough Translation Review',
    ]);
  });

  it('shows empty state when all migrations are inapplicable', async () => {
    el = await mount({
      migrations: [
        makeOp('secret-hub-id-migration', 'Migrate Local Secrets', {
          category: 'migration',
          applicable: false,
        }),
        makeOp('project-storage-migrate', 'Migrate Project Storage', {
          category: 'migration',
          applicable: false,
        }),
      ],
    });

    const migSection = sectionByTitle(el, 'Migrations');
    expect(cardTitlesIn(migSection)).toEqual([]);
    expect(migSection?.querySelector('.empty-inline')?.textContent?.trim()).toBe(
      'No migrations registered.'
    );
  });

  it('defaults operations and migrations without an applicable field to visible', async () => {
    el = await mount({
      migrations: [makeOp('legacy-migration', 'Legacy Migration', { category: 'migration' })],
      operations: [makeOp('legacy-op', 'Legacy Op')],
    });

    expect(cardTitlesIn(sectionByTitle(el, 'Migrations'))).toEqual(['Legacy Migration']);
    expect(cardTitlesIn(sectionByTitle(el, 'Routine Operations'))).toEqual(['Legacy Op']);
  });
});
