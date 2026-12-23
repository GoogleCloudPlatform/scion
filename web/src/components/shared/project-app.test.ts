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

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { buildApplicationSourceUrl, shortCommit } from '../../client/project-app.js';
import type { ProjectAppBinding, ProjectAppUpgradeResponse } from '../../client/project-app.js';
import type { ImportPlan } from '../../client/project-bundle.js';
import type { ScionProjectAppBindingCard } from './project-app-binding-card.js';
import type { ScionProjectAppDiffDialog } from './project-app-diff-dialog.js';
import type { ImportPanelStateDetail, ScionProjectImportPanel } from './project-import-panel.js';

function requestUrl(input: RequestInfo | URL): string {
  if (typeof input === 'string') return input;
  if (input instanceof URL) return input.toString();
  return input.url;
}

function parseJsonBody(body: BodyInit | null | undefined): Record<string, unknown> {
  return typeof body === 'string' ? (JSON.parse(body) as Record<string, unknown>) : {};
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const SAMPLE_BINDING: ProjectAppBinding = {
  id: 'bind-1',
  projectId: 'proj-app-1',
  sourceKind: 'scm',
  sourceUrl: 'https://github.com/acme/scion-code-review',
  ref: 'main',
  commit: 'a1b2c3d4e5f60001',
  digest: 'sha256:8f41c09e2a1b0000000000000000000000000000000000000000000000000001',
  name: 'Code Review Suite',
  version: 'v1.3.0',
  mountName: 'code-review',
  pathOnPath: true,
  applyState: 'ok',
  revision: 4,
  history: [
    {
      digest: 'sha256:5b10e42a99990000000000000000000000000000000000000000000000000002',
      commit: '9d8e7f601234',
      ref: 'main',
      version: 'v1.2.0',
      at: '2026-12-08T10:00:00Z',
      by: 'alice@acme.dev',
    },
  ],
  createdAt: '2026-12-01T10:00:00Z',
  updatedAt: '2026-12-10T10:00:00Z',
};

const SAMPLE_UPGRADE_DRY_RUN: ProjectAppUpgradeResponse = {
  dryRun: true,
  snapshotDigest: 'sha256:3c92b71f00000000000000000000000000000000000000000000000000000003',
  sourceCommit: 'e4f5g6h78901',
  plan: {
    from: { digest: SAMPLE_BINDING.digest, commit: SAMPLE_BINDING.commit, version: 'v1.3.0' },
    to: {
      digest: 'sha256:3c92b71f00000000000000000000000000000000000000000000000000000003',
      commit: 'e4f5g6h78901',
      version: 'v1.4.0',
    },
    items: [
      { kind: 'skill', slug: 'security-audit', op: 'add' },
      { kind: 'template', slug: 'reviewer', op: 'update' },
      { kind: 'template', slug: 'legacy-linter', op: 'remove' },
      { kind: 'template', slug: 'coder', op: 'unchanged' },
    ],
    settings: [
      {
        key: 'defaultModel',
        oldDefault: 'sonnet-4',
        newDefault: 'opus-4',
        current: 'sonnet-4',
        outcome: 'follow',
        effective: 'opus-4',
      },
      {
        key: 'defaultMaxTurns',
        oldDefault: '50',
        newDefault: '75',
        current: '120',
        outcome: 'keep-override',
        effective: '120',
      },
    ],
    envValues: [
      {
        key: 'LOG_LEVEL',
        oldDefault: 'info',
        newDefault: 'warn',
        current: 'debug',
        outcome: 'keep-override',
        effective: 'debug',
      },
    ],
    newRequirements: [{ kind: 'secret', key: 'SEMGREP_API_TOKEN', description: 'Semgrep token' }],
    executableChanges: [
      {
        kind: 'bin',
        target: 'bin/review-cli',
        op: 'update',
        summary: 'CLI binary updated',
        hasBinary: true,
      },
    ],
    shadowed: ['jq'],
    affectedAgents: ['reviewer-1', 'coder-2'],
  },
};

describe('project-app helpers', () => {
  it('formats short commit SHAs', () => {
    expect(shortCommit('a1b2c3d4e5f6')).toBe('a1b2c3d');
    expect(shortCommit('')).toBe('');
    expect(shortCommit(undefined)).toBe('');
  });

  it('composes SCM source URLs with /tree/<ref> and optional sub-path', () => {
    expect(buildApplicationSourceUrl('https://github.com/acme/app', 'v1.3.0')).toBe(
      'https://github.com/acme/app/tree/v1.3.0'
    );
    expect(buildApplicationSourceUrl('https://github.com/acme/app', 'release/v1')).toBe(
      'https://github.com/acme/app/tree/release/v1'
    );
    expect(
      buildApplicationSourceUrl('https://github.com/acme/app', 'v1.3.0', 'apps/code-review')
    ).toBe('https://github.com/acme/app/tree/v1.3.0/apps/code-review');
    expect(
      buildApplicationSourceUrl('https://github.com/acme/app/tree/main/apps/x', 'v2.0.0')
    ).toBe('https://github.com/acme/app/tree/main/apps/x');
  });
});

describe('scion-project-app-binding-card', () => {
  const originalFetch = globalThis.fetch;

  beforeAll(async () => {
    await import('./project-app-binding-card.js');
    await import('./project-app-diff-dialog.js');
  });

  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
  });

  it('renders bound app details and Update-available badge when latest.commit differs', async () => {
    globalThis.fetch = vi.fn(() =>
      Promise.resolve(
        jsonResponse({
          binding: SAMPLE_BINDING,
          latest: { commit: 'e4f5g6h78901', checkedAt: '2026-12-13T19:00:00Z' },
        })
      )
    ) as unknown as typeof fetch;

    const card = document.createElement(
      'scion-project-app-binding-card'
    ) as ScionProjectAppBindingCard;
    card.projectId = 'proj-app-1';
    card.canUpdate = true;
    document.body.append(card);

    await vi.waitFor(() => {
      expect(card.shadowRoot?.querySelector('[data-app-binding-card]')).toBeTruthy();
    });

    expect(card.shadowRoot?.querySelector('[data-app-name]')?.textContent).toContain(
      'Code Review Suite'
    );
    expect(card.shadowRoot?.querySelector('[data-app-version]')?.textContent).toContain('v1.3.0');
    expect(card.shadowRoot?.querySelector('[data-update-available-badge]')?.textContent).toContain(
      'Update available'
    );
    expect(card.shadowRoot?.querySelector('[data-app-apply-state]')?.textContent).toContain(
      'apply_state: ok'
    );
  });

  it('shows apply-incomplete banner when applyState is failed and disables Upgrade for upload source', async () => {
    globalThis.fetch = vi.fn(() =>
      Promise.resolve(
        jsonResponse({
          binding: { ...SAMPLE_BINDING, sourceKind: 'upload', applyState: 'failed', history: [] },
        })
      )
    ) as unknown as typeof fetch;

    const card = document.createElement(
      'scion-project-app-binding-card'
    ) as ScionProjectAppBindingCard;
    card.projectId = 'proj-app-1';
    card.canUpdate = true;
    document.body.append(card);

    await vi.waitFor(() => {
      expect(card.shadowRoot?.querySelector('[data-app-apply-incomplete-banner]')).toBeTruthy();
    });

    const upgradeBtn = card.shadowRoot?.querySelector('[data-app-upgrade-btn]') as HTMLElement;
    expect(upgradeBtn.hasAttribute('disabled')).toBe(true);
    expect(card.shadowRoot?.querySelector('[data-update-available-badge]')).toBeNull();
  });

  it('submits expectedRevision on Detach confirmation', async () => {
    const calls: Array<{ url: string; init?: RequestInit }> = [];
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      calls.push({ url, init });
      if (url.endsWith('/app/detach')) {
        return Promise.resolve(jsonResponse({ detached: true, projectId: 'proj-app-1' }));
      }
      return Promise.resolve(jsonResponse({ binding: SAMPLE_BINDING }));
    }) as unknown as typeof fetch;

    const card = document.createElement(
      'scion-project-app-binding-card'
    ) as ScionProjectAppBindingCard;
    card.projectId = 'proj-app-1';
    card.canUpdate = true;
    document.body.append(card);

    await vi.waitFor(() => {
      expect(card.shadowRoot?.querySelector('[data-app-detach-btn]')).toBeTruthy();
    });

    (card.shadowRoot?.querySelector('[data-app-detach-btn]') as HTMLElement).click();
    await card.updateComplete;
    (card.shadowRoot?.querySelector('[data-confirm-detach-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(calls.some((c) => c.url.endsWith('/app/detach'))).toBe(true);
    });
    const detachCall = calls.find((c) => c.url.endsWith('/app/detach'))!;
    expect(parseJsonBody(detachCall.init?.body)).toEqual({ expectedRevision: 4 });
  });

  it('renders an inline error alert when loading the binding fails with a non-404 status', async () => {
    globalThis.fetch = vi.fn(() =>
      Promise.resolve(jsonResponse({ error: { message: 'database unavailable' } }, 500))
    ) as unknown as typeof fetch;

    const card = document.createElement(
      'scion-project-app-binding-card'
    ) as ScionProjectAppBindingCard;
    card.projectId = 'proj-app-1';
    card.canUpdate = true;
    document.body.append(card);

    await vi.waitFor(() => {
      expect(card.shadowRoot?.querySelector('[data-app-binding-load-error]')).toBeTruthy();
    });
    expect(card.shadowRoot?.querySelector('[data-app-binding-load-error]')?.textContent).toContain(
      'database unavailable'
    );
  });

  it('refreshes binding state and revision after a failed upgrade so Retry Upgrade uses the updated revision', async () => {
    let currentBinding: ProjectAppBinding = { ...SAMPLE_BINDING, revision: 4, applyState: 'ok' };
    const upgradeBodies: Array<Record<string, unknown>> = [];
    let failNextApply = true;

    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.endsWith('/app/upgrade')) {
        const body = parseJsonBody(init?.body);
        upgradeBodies.push(body);
        if (!body.dryRun && failNextApply) {
          failNextApply = false;
          currentBinding = { ...currentBinding, revision: 6, applyState: 'failed' };
          return Promise.resolve(
            jsonResponse({ error: { message: 'apply failed mid-upgrade' } }, 500)
          );
        }
        return Promise.resolve(
          jsonResponse({ ...SAMPLE_UPGRADE_DRY_RUN, dryRun: Boolean(body.dryRun) })
        );
      }
      return Promise.resolve(jsonResponse({ binding: currentBinding }));
    }) as unknown as typeof fetch;

    const card = document.createElement(
      'scion-project-app-binding-card'
    ) as ScionProjectAppBindingCard;
    card.projectId = 'proj-app-1';
    card.canUpdate = true;
    document.body.append(card);

    await vi.waitFor(() => {
      expect(card.shadowRoot?.querySelector('[data-app-upgrade-btn]')).toBeTruthy();
    });

    (card.shadowRoot?.querySelector('[data-app-upgrade-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      const dlg = card.shadowRoot?.querySelector(
        'scion-project-app-diff-dialog'
      ) as ScionProjectAppDiffDialog | null;
      expect(dlg?.shadowRoot?.querySelector('[data-exec-ack-checkbox]')).toBeTruthy();
    });

    const dialog = card.shadowRoot?.querySelector(
      'scion-project-app-diff-dialog'
    ) as ScionProjectAppDiffDialog;
    const ack = dialog.shadowRoot?.querySelector('[data-exec-ack-checkbox]') as HTMLElement & {
      checked: boolean;
    };
    ack.checked = true;
    ack.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await dialog.updateComplete;

    (dialog.shadowRoot?.querySelector('[data-confirm-app-diff-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(card.shadowRoot?.querySelector('[data-app-apply-incomplete-banner]')).toBeTruthy();
    });
    expect(card.shadowRoot?.querySelector('[data-app-upgrade-btn]')?.textContent).toContain(
      'Retry Upgrade'
    );

    // Retry submits with refreshed revision 6
    (dialog.shadowRoot?.querySelector('[data-confirm-app-diff-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(upgradeBodies.length).toBe(3);
    });
    expect(upgradeBodies[1].expectedRevision).toBe(4);
    expect(upgradeBodies[2].expectedRevision).toBe(6);
  });
});

describe('scion-project-app-diff-dialog', () => {
  const originalFetch = globalThis.fetch;

  beforeAll(async () => {
    await import('./project-app-diff-dialog.js');
  });

  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
  });

  it('renders upgrade diff, blocks apply until executable changes acknowledged, and sends expectedDigest', async () => {
    const requests: Array<{ url: string; body: Record<string, unknown> }> = [];
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      const body = parseJsonBody(init?.body);
      requests.push({ url, body });
      return Promise.resolve(
        jsonResponse({ ...SAMPLE_UPGRADE_DRY_RUN, dryRun: Boolean(body.dryRun) })
      );
    }) as unknown as typeof fetch;

    const dialog = document.createElement(
      'scion-project-app-diff-dialog'
    ) as ScionProjectAppDiffDialog;
    dialog.projectId = 'proj-app-1';
    dialog.binding = SAMPLE_BINDING;
    dialog.mode = 'upgrade';
    dialog.open = true;
    document.body.append(dialog);

    await vi.waitFor(() => {
      expect(dialog.shadowRoot?.querySelector('[data-executable-changes-section]')).toBeTruthy();
    });

    expect(
      dialog.shadowRoot?.querySelector('[data-affected-agents-notice]')?.textContent
    ).toContain('2 agents affected');
    expect(dialog.shadowRoot?.querySelector('[data-plan-settings-merge]')?.textContent).toContain(
      'keep-override (120)'
    );
    expect(dialog.shadowRoot?.querySelector('[data-plan-new-requirements]')?.textContent).toContain(
      'SEMGREP_API_TOKEN'
    );

    const confirmBtn = dialog.shadowRoot?.querySelector(
      '[data-confirm-app-diff-btn]'
    ) as HTMLElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);

    const ackCheckbox = dialog.shadowRoot?.querySelector(
      '[data-exec-ack-checkbox]'
    ) as HTMLElement & { checked: boolean };
    ackCheckbox.checked = true;
    ackCheckbox.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await dialog.updateComplete;

    expect(confirmBtn.hasAttribute('disabled')).toBe(false);
    confirmBtn.click();

    await vi.waitFor(() => {
      expect(requests.length).toBe(2);
    });
    expect(requests[1].body).toMatchObject({
      dryRun: false,
      expectedRevision: 4,
      expectedDigest: SAMPLE_UPGRADE_DRY_RUN.snapshotDigest,
      acknowledgeExecutableContent: true,
    });
  });

  it('invalidates the stale dry-run plan when Target Ref is edited', async () => {
    globalThis.fetch = vi.fn(() =>
      Promise.resolve(jsonResponse({ ...SAMPLE_UPGRADE_DRY_RUN, dryRun: true }))
    ) as unknown as typeof fetch;

    const dialog = document.createElement(
      'scion-project-app-diff-dialog'
    ) as ScionProjectAppDiffDialog;
    dialog.projectId = 'proj-app-1';
    dialog.binding = SAMPLE_BINDING;
    dialog.mode = 'upgrade';
    dialog.open = true;
    document.body.append(dialog);

    await vi.waitFor(() => {
      expect(dialog.shadowRoot?.querySelector('[data-executable-changes-section]')).toBeTruthy();
    });

    const ackCheckbox = dialog.shadowRoot?.querySelector(
      '[data-exec-ack-checkbox]'
    ) as HTMLElement & { checked: boolean };
    ackCheckbox.checked = true;
    ackCheckbox.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await dialog.updateComplete;

    const confirmBtn = dialog.shadowRoot?.querySelector(
      '[data-confirm-app-diff-btn]'
    ) as HTMLElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(false);

    const refInput = dialog.shadowRoot?.querySelector('[data-upgrade-ref-input]') as HTMLElement & {
      value: string;
    };
    refInput.value = 'v2.0.0';
    refInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await dialog.updateComplete;

    expect(dialog.shadowRoot?.querySelector('[data-executable-changes-section]')).toBeNull();
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);
  });
});

describe('scion-project-import-panel (application git mode)', () => {
  const originalFetch = globalThis.fetch;

  beforeAll(async () => {
    await import('./project-import-panel.js');
  });

  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
  });

  it('fetches dry-run plan via JSON POST /api/v1/projects/import with application.bind=true', async () => {
    const plan: ImportPlan = {
      digest: 'sha256:8f41c09e2a1b0000000000000000000000000000000000000000000000000001',
      snapshotDigest: 'sha256:8f41c09e2a1b0000000000000000000000000000000000000000000000000001',
      sourceCommit: 'a1b2c3d4e5f6',
      name: 'Code Review Suite',
      slug: 'code-review-suite',
      manifest: {
        apiVersion: 'scion.dev/v1alpha2',
        name: 'code-review',
        displayName: 'Code Review Suite',
        version: 'v1.3.0',
        templateCount: 1,
      },
      application: {
        mountName: 'code-review',
        pathOnPath: true,
        binFiles: ['bin/review-cli'],
        hasBinaries: true,
        fileCount: 5,
        totalBytes: 20480,
      },
      items: [{ id: 'template/reviewer', kind: 'template', slug: 'reviewer', mode: 'full' }],
      acknowledgements: [
        {
          itemId: 'pre-start-hook/setup',
          kind: 'pre_start_hook',
          title: 'Pre-start hook: setup',
          script: '#!/usr/bin/env bash\nreview-cli --check-env\n',
          sha256: '4d19c8a21b0f',
        },
      ],
    };

    const requests: Array<{ body: Record<string, unknown> }> = [];
    globalThis.fetch = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      requests.push({ body: parseJsonBody(init?.body) });
      return Promise.resolve(jsonResponse(plan));
    }) as unknown as typeof fetch;

    const panel = document.createElement('scion-project-import-panel') as ScionProjectImportPanel;
    panel.sourceMode = 'application';
    let lastState: ImportPanelStateDetail | null = null;
    panel.addEventListener('import-state-change', (e: Event) => {
      lastState = (e as CustomEvent<ImportPanelStateDetail>).detail;
    });
    document.body.append(panel);
    await panel.updateComplete;

    const urlInput = panel.shadowRoot?.querySelector('[data-app-repo-url]') as HTMLElement & {
      value: string;
    };
    urlInput.value = 'https://github.com/acme/scion-code-review';
    urlInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));

    const refInput = panel.shadowRoot?.querySelector('[data-app-source-ref]') as HTMLElement & {
      value: string;
    };
    refInput.value = 'v1.3.0';
    refInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await panel.updateComplete;

    (panel.shadowRoot?.querySelector('[data-app-fetch-preview-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelector('[data-app-snapshot-summary]')).toBeTruthy();
    });

    expect(requests[0].body).toMatchObject({
      dryRun: true,
      sourceUrl: 'https://github.com/acme/scion-code-review/tree/v1.3.0',
      application: { bind: true },
    });
    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.request).toMatchObject({
      sourceUrl: 'https://github.com/acme/scion-code-review/tree/v1.3.0',
      expectedSourceCommit: 'a1b2c3d4e5f6',
      application: { bind: true },
    });

    // Editing ref invalidates the stale resolved URL and dry-run plan
    refInput.value = 'v2.0.0';
    refInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await panel.updateComplete;

    expect(panel.shadowRoot?.querySelector('[data-app-snapshot-summary]')).toBeNull();
    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.plan).toBeNull();
  });

  it('defaults an application bundle with unspecified workspace to shared and agrees with create', async () => {
    const plan: ImportPlan = {
      digest: 'sha256:a139269fccd1f048e981dfff8b7a09e627cb2f539eb23fd02a8926a9e06d074b',
      sourceCommit: '421b5ca7fc074b58764607f7ec9fd659a067ac47',
      name: 'Agent Team',
      slug: 'agent-team',
      manifest: {
        apiVersion: 'scion.dev/v1alpha2',
        name: 'agent-team',
        displayName: 'Agent Team',
        version: '0.1.0',
        templateCount: 1,
      },
      items: [{ id: 'template/dev', kind: 'template', slug: 'dev', mode: 'full' }],
      warnings: [],
    };

    globalThis.fetch = vi.fn(() => Promise.resolve(jsonResponse(plan))) as unknown as typeof fetch;

    const panel = document.createElement('scion-project-import-panel') as ScionProjectImportPanel;
    panel.sourceMode = 'application';
    let lastState: ImportPanelStateDetail | null = null;
    panel.addEventListener('import-state-change', (e: Event) => {
      lastState = (e as CustomEvent<ImportPanelStateDetail>).detail;
    });
    document.body.append(panel);
    await panel.updateComplete;

    const urlInput = panel.shadowRoot?.querySelector('[data-app-repo-url]') as HTMLElement & {
      value: string;
    };
    urlInput.value = 'https://github.com/scion-frontiers/agent-team';
    urlInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await panel.updateComplete;

    (panel.shadowRoot?.querySelector('[data-app-fetch-preview-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelector('[data-import-inspection-panel]')).toBeTruthy();
    });

    expect(lastState?.canSubmit).toBe(true);
    expect(lastState?.request.workspaceMode).toBe('shared');
    expect(lastState?.request.gitRemote).toBeUndefined();
    expect(
      panel.shadowRoot?.querySelector('[data-import-validity-badge]')?.getAttribute('variant')
    ).toBe('success');
  });
});

describe('scion-project-app-diff-dialog (attach mode)', () => {
  const originalFetch = globalThis.fetch;

  beforeAll(async () => {
    await import('./project-app-diff-dialog.js');
  });

  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
  });

  it('previews attach, invalidates plan and resets ack on conflict resolution change, and pins digest/commit on apply', async () => {
    const requests: Array<{ url: string; body: Record<string, unknown> }> = [];
    let callCount = 0;
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      const body = parseJsonBody(init?.body);
      requests.push({ url, body });
      callCount++;
      if (callCount === 1) {
        // First preview returns a conflict and an executable change
        return Promise.resolve(
          jsonResponse({
            dryRun: true,
            snapshotDigest: SAMPLE_UPGRADE_DRY_RUN.snapshotDigest,
            sourceCommit: 'deadbeef12345678',
            plan: {
              from: { digest: '' },
              to: {
                digest: SAMPLE_UPGRADE_DRY_RUN.snapshotDigest,
                commit: 'deadbeef12345678',
                version: '1.0.0',
              },
              items: [{ kind: 'template', slug: 'worker', op: 'add' }],
              conflicts: [
                {
                  itemId: 'template/worker',
                  kind: 'template',
                  slug: 'worker',
                  reason: 'template "worker" already exists',
                  options: ['adopt', 'replace', 'keep', 'rename'],
                },
              ],
              executableChanges: [
                { kind: 'bin', target: 'bin/tool', op: 'add', summary: 'bin/tool added' },
              ],
            },
          })
        );
      }
      // Second preview (after resolving conflict) and apply
      return Promise.resolve(
        jsonResponse({
          dryRun: Boolean(body.dryRun),
          snapshotDigest: SAMPLE_UPGRADE_DRY_RUN.snapshotDigest,
          sourceCommit: 'deadbeef12345678',
          plan: {
            from: { digest: '' },
            to: {
              digest: SAMPLE_UPGRADE_DRY_RUN.snapshotDigest,
              commit: 'deadbeef12345678',
              version: '1.0.0',
            },
            items: [{ kind: 'template', slug: 'worker', op: 'adopt', resolution: 'adopt' }],
            executableChanges: [
              { kind: 'bin', target: 'bin/tool', op: 'add', summary: 'bin/tool added' },
            ],
          },
          binding: body.dryRun ? undefined : { ...SAMPLE_BINDING, revision: 2 },
        })
      );
    }) as unknown as typeof fetch;

    const dialog = document.createElement(
      'scion-project-app-diff-dialog'
    ) as ScionProjectAppDiffDialog;
    dialog.projectId = 'proj-attach-1';
    dialog.mode = 'attach';
    dialog.open = true;
    document.body.append(dialog);
    await dialog.updateComplete;

    const urlInput = dialog.shadowRoot?.querySelector(
      '[data-attach-source-url-input]'
    ) as HTMLElement & {
      value: string;
    };
    urlInput.value = 'https://github.com/acme/demo-app';
    urlInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await dialog.updateComplete;

    (dialog.shadowRoot?.querySelector('[data-preview-attach-btn]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(dialog.shadowRoot?.querySelector('[data-plan-conflicts]')).toBeTruthy();
    });

    // Check executable ack, then change conflict resolution -> must invalidate plan & reset ack (SEC-2)
    const ack1 = dialog.shadowRoot?.querySelector('[data-exec-ack-checkbox]') as HTMLElement & {
      checked: boolean;
    };
    ack1.checked = true;
    ack1.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await dialog.updateComplete;

    const select = dialog.shadowRoot?.querySelector(
      '[data-conflict-select="template/worker"]'
    ) as HTMLElement & {
      value: string;
    };
    select.value = 'adopt';
    select.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await dialog.updateComplete;

    // Plan must be cleared and Apply disabled until re-previewed
    expect(dialog.shadowRoot?.querySelector('[data-executable-changes-section]')).toBeNull();
    const confirmBtn = dialog.shadowRoot?.querySelector(
      '[data-confirm-app-diff-btn]'
    ) as HTMLElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);

    // Re-preview with the resolution
    (dialog.shadowRoot?.querySelector('[data-preview-attach-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(dialog.shadowRoot?.querySelector('[data-executable-changes-section]')).toBeTruthy();
    });

    // Ack must start unchecked after re-preview
    const ack2 = dialog.shadowRoot?.querySelector('[data-exec-ack-checkbox]') as HTMLElement & {
      checked: boolean;
    };
    expect(ack2.hasAttribute('checked')).toBe(false);
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);

    ack2.checked = true;
    ack2.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await dialog.updateComplete;

    expect(confirmBtn.hasAttribute('disabled')).toBe(false);
    confirmBtn.click();

    await vi.waitFor(() => {
      expect(requests.length).toBe(3);
    });
    expect(requests[2].url).toContain('/api/v1/projects/proj-attach-1/app/attach');
    expect(requests[2].body).toMatchObject({
      sourceUrl: 'https://github.com/acme/demo-app',
      dryRun: false,
      expectedDigest: SAMPLE_UPGRADE_DRY_RUN.snapshotDigest,
      expectedSourceCommit: 'deadbeef12345678',
      acknowledgeExecutableContent: true,
      resolutions: { 'template/worker': 'adopt' },
    });
  });
});
