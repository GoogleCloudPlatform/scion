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

import {
  defaultBundleFilename,
  dryRunImportBundleFromUrl,
  executeImportApplication,
  executeImportBundle,
  executeImportBundleFromUrl,
  formatProjectImportErrorItems,
  ProjectImportError,
  shortCommit,
  shortDigest,
  validateBundleSlug,
  validateImportSourceUrl,
  type ChecklistItem,
  type ImportPlan,
} from '../../client/project-bundle.js';
import {
  buildChecklistItemHref,
  checklistDismissStorageKey,
  ScionProjectImportChecklistBanner,
} from './project-import-checklist-banner.js';
import './bundle-item-tree.js';
import type { ScionBundleItemTree, BundleTreeItem } from './bundle-item-tree.js';
import './project-import-panel.js';
import type { ImportPanelStateDetail, ScionProjectImportPanel } from './project-import-panel.js';
import type { Project } from '../../shared/types.js';

describe('project-bundle helpers', () => {
  it('validates bundle slugs against slug rules and max length', () => {
    expect(validateBundleSlug('web-dev-team')).toBeNull();
    expect(validateBundleSlug('a')).toBeNull();
    expect(validateBundleSlug('')).toBe('Name is required.');
    expect(validateBundleSlug('Web_Dev')).toContain('lowercase');
    expect(validateBundleSlug('-leading-hyphen')).toContain('lowercase');
    expect(validateBundleSlug('a'.repeat(64))).toContain('63');
  });

  it('formats short sha256 digests and default filenames', () => {
    expect(shortDigest('sha256:3fa19c08e4b2999999')).toBe('sha256:3fa19c08e4b2');
    expect(shortDigest('3fa19c08e4b2999999')).toBe('sha256:3fa19c08e4b2');
    expect(shortDigest('')).toBe('');
    expect(defaultBundleFilename('web-dev-team', '1.2.0')).toBe(
      'web-dev-team-1.2.0.scion-project.tgz'
    );
    expect(defaultBundleFilename('web-dev-team')).toBe('web-dev-team.scion-project.tgz');
  });

  it('builds checklist deep-link URLs for secrets, env vars, and requirements', () => {
    const secretItem: ChecklistItem = {
      kind: 'secret',
      key: 'OPENAI_API_KEY',
      secretType: 'file',
      target: '~/.ssh/key',
      description: 'API key',
    };
    const secretHref = buildChecklistItemHref('proj-1', secretItem);
    expect(secretHref).toContain('/projects/proj-1/settings?');
    expect(secretHref).toContain('tab=secrets');
    expect(secretHref).toContain('addSecret=OPENAI_API_KEY');
    expect(secretHref).toContain('secretType=file');
    expect(secretHref).toContain('secretTarget=%7E%2F.ssh%2Fkey');

    const envHref = buildChecklistItemHref('proj-1', {
      kind: 'env',
      key: 'API_BASE_URL',
      description: 'Staging base',
    });
    expect(envHref).toContain('tab=env-vars');
    expect(envHref).toContain('addEnvVar=API_BASE_URL');

    const reqHref = buildChecklistItemHref('proj-1', {
      kind: 'requirement',
      key: 'default',
    });
    expect(reqHref).toBe('/projects/proj-1/settings?tab=templates');
  });
});

describe('scion-bundle-item-tree', () => {
  let el: ScionBundleItemTree;

  const sampleItems: BundleTreeItem[] = [
    { id: 'template/coder', kind: 'template', slug: 'coder', mode: 'full', defaultSelected: true },
    {
      id: 'template/reviewer',
      kind: 'template',
      slug: 'reviewer',
      mode: 'full',
      defaultSelected: true,
    },
    {
      id: 'setting/defaultTemplate',
      kind: 'setting',
      slug: 'defaultTemplate',
      mode: 'full',
      defaultSelected: true,
      dependsOn: ['template/coder'],
    },
    {
      id: 'secret/OPENAI_API_KEY',
      kind: 'secret',
      slug: 'OPENAI_API_KEY',
      mode: 'declaration',
      defaultSelected: true,
    },
    {
      id: 'gcp-sa/sa-1',
      kind: 'gcp-sa',
      slug: 'sa-1',
      mode: 'excluded',
      defaultSelected: false,
      reason: 'GCP service accounts are specific to this Hub',
    },
  ];

  beforeEach(() => {
    el = document.createElement('scion-bundle-item-tree') as ScionBundleItemTree;
    document.body.appendChild(el);
  });

  afterEach(() => {
    el.remove();
  });

  it('renders tri-state group checkboxes, declaration badges, excluded reasons, and inline dependency warnings', async () => {
    el.items = sampleItems;
    el.excludedIds = ['template/coder'];
    await el.updateComplete;

    const groupCb = el.shadowRoot?.querySelector('[data-group-checkbox="templates"]');
    expect(groupCb).toBeTruthy();
    expect(groupCb?.hasAttribute('indeterminate')).toBe(true);
    expect(groupCb?.hasAttribute('checked')).toBe(false);

    const depWarn = el.shadowRoot?.querySelector('[data-dep-warning="template/coder"]');
    expect(depWarn?.textContent).toContain('setting/defaultTemplate');

    const declBadge = el.shadowRoot?.querySelector('[data-declaration-badge]');
    expect(declBadge?.textContent).toContain('Value not exported');

    const excludedReason = el.shadowRoot?.querySelector('[data-excluded-reason]');
    expect(excludedReason?.getAttribute('data-excluded-reason')).toBe(
      'GCP service accounts are specific to this Hub'
    );
  });

  it('matches server warnings using item ID boundaries (no substring false positives)', async () => {
    el.items = [
      {
        id: 'template/coder',
        kind: 'template',
        slug: 'coder',
        mode: 'full',
        defaultSelected: true,
      },
      {
        id: 'template/coder-reviewer',
        kind: 'template',
        slug: 'coder-reviewer',
        mode: 'full',
        defaultSelected: true,
      },
    ];
    el.excludedIds = ['template/coder', 'template/coder-reviewer'];
    el.warnings = ['Unchecking template/coder-reviewer clears setting/reviewTemplate.'];
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-dep-warning="template/coder"]')).toBeNull();
    const reviewerWarn = el.shadowRoot?.querySelector(
      '[data-dep-warning="template/coder-reviewer"]'
    );
    expect(reviewerWarn?.textContent).toContain('setting/reviewTemplate');
  });
});

describe('scion-project-import-checklist-banner', () => {
  const originalFetch = globalThis.fetch;

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    document.body.innerHTML = '';
  });

  it('fetches checklist, persists dismissal in localStorage, and auto-hides when empty', async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          checklist: [
            { kind: 'secret', key: 'OPENAI_API_KEY', secretType: 'environment' },
            { kind: 'env', key: 'API_BASE_URL' },
          ],
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    globalThis.fetch = fetchMock as typeof fetch;

    const el = document.createElement(
      'scion-project-import-checklist-banner'
    ) as ScionProjectImportChecklistBanner;
    el.projectId = 'proj-imported';
    el.project = {
      id: 'proj-imported',
      name: 'Acme Web',
      slug: 'acme-web',
      annotations: {
        'scion.io/bundle-name': 'Web Dev Team',
        'scion.io/bundle-version': '1.2.0',
        'scion.io/bundle-digest': 'sha256:3fa19c08e4b2aaaa',
      },
    } as Project & { annotations: Record<string, string> };
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-import-checklist-banner]')).toBeTruthy();
    });

    expect(el.shadowRoot?.textContent).toContain('2 setup steps remaining');
    expect(
      el.shadowRoot?.querySelector('[data-checklist-item="secret:OPENAI_API_KEY"]')
    ).toBeTruthy();

    const dismissBtn = el.shadowRoot?.querySelector('[data-checklist-dismiss]') as HTMLElement;
    dismissBtn.click();
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-import-checklist-banner]')).toBeNull();
    expect(
      localStorage.getItem(checklistDismissStorageKey('proj-imported', 'sha256:3fa19c08e4b2aaaa'))
    ).toBe('true');
  });
});

describe('project-settings checklist deep-link prefill', () => {
  const originalFetch = globalThis.fetch;

  afterEach(() => {
    globalThis.fetch = originalFetch;
    document.body.innerHTML = '';
    window.history.replaceState({}, '', '/');
  });

  it('defers secret prefill until async loadProject() finishes and mounts scion-secret-list', async () => {
    await import('../pages/project-settings.js');

    window.history.replaceState(
      {},
      '',
      '/projects/proj-deep-1/settings?tab=secrets&addSecret=OPENAI_API_KEY&secretType=file&secretTarget=~%2F.ssh%2Fkey&secretDesc=OpenAI+key'
    );

    const fetchMock = vi.fn().mockImplementation(async (input: RequestInfo | URL) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.endsWith('/api/v1/projects/proj-deep-1')) {
        // Yield a macrotask so connectedCallback's initial updateComplete runs while loading === true
        await new Promise((r) => setTimeout(r, 10));
        return new Response(
          JSON.stringify({
            id: 'proj-deep-1',
            name: 'Acme Web',
            slug: 'acme-web',
            _capabilities: { actions: ['read', 'update', 'delete'] },
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      return new Response(JSON.stringify({ items: [], secrets: [], envVars: [], templates: [] }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    });
    globalThis.fetch = fetchMock as typeof fetch;

    const settingsEl = document.createElement('scion-page-project-settings') as HTMLElement & {
      projectId: string;
    };
    settingsEl.projectId = 'proj-deep-1';
    document.body.appendChild(settingsEl);

    await vi.waitFor(() => {
      const secretList = settingsEl.shadowRoot?.querySelector('scion-secret-list') as
        | (HTMLElement & {
            dialogOpen?: boolean;
            dialogKey?: string;
            dialogType?: string;
            dialogTarget?: string;
            dialogDescription?: string;
          })
        | null;
      expect(secretList).toBeTruthy();
      expect(secretList?.dialogOpen).toBe(true);
      expect(secretList?.dialogKey).toBe('OPENAI_API_KEY');
      expect(secretList?.dialogType).toBe('file');
      expect(secretList?.dialogTarget).toBe('~/.ssh/key');
      expect(secretList?.dialogDescription).toBe('OpenAI key');
    });

    // One-shot query params were stripped from the URL
    expect(window.location.search).not.toContain('addSecret');
  });
});

describe('remote URL bundle import helpers and client', () => {
  const originalFetch = globalThis.fetch;

  afterEach(() => {
    globalThis.fetch = originalFetch;
  });

  it('validates remote bundle sourceUrl values and formats short commit SHAs', () => {
    expect(validateImportSourceUrl('https://github.com/org/repo/tree/main/bundle')).toBeNull();
    expect(validateImportSourceUrl('http://example.com/team.scion-project.tgz')).toBeNull();
    expect(validateImportSourceUrl(':gcs:my-bucket/templates/web-dev')).toBeNull();

    expect(validateImportSourceUrl('')).toBe('Enter a remote bundle URL.');
    expect(validateImportSourceUrl('   ')).toBe('Enter a remote bundle URL.');
    expect(validateImportSourceUrl('https://github.com/org/repo\nfoo')).toContain('control');
    expect(validateImportSourceUrl('/local/path/bundle.tgz')).toContain('https://');
    expect(validateImportSourceUrl('file:///etc/passwd')).toContain('https://');
    expect(validateImportSourceUrl('https://')).toContain('valid');
    expect(validateImportSourceUrl(':')).toContain('rclone');

    expect(shortCommit('abcdef0123456789abcdef0123456789abcdef01')).toBe('abcdef012345');
    expect(shortCommit('')).toBe('');
    expect(shortCommit(undefined)).toBe('');
  });

  it('sends JSON payloads for URL dry-run and real import, and strips URL fields from multipart uploads', async () => {
    const calls: Array<{ url: string; init?: RequestInit }> = [];
    const fetchMock = vi.fn().mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      calls.push({ url, init });
      return Promise.resolve(
        new Response(
          JSON.stringify({
            digest: 'sha256:111122223333',
            sourceCommit: 'deadbeef00112233445566778899aabbccddeeff',
            project: { id: 'p-1', name: 'Demo', slug: 'demo' },
            items: [],
            manifest: { apiVersion: 'scion.dev/v1alpha1', name: 'demo', templateCount: 0 },
            name: 'Demo',
            slug: 'demo',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });
    globalThis.fetch = fetchMock as typeof fetch;

    await dryRunImportBundleFromUrl('  https://github.com/org/repo/tree/main/bundle  ', {
      asTemplate: true,
    });
    expect(calls[0].url).toBe('/api/v1/projects/import');
    expect((calls[0].init?.headers as Record<string, string>)['Content-Type']).toBe(
      'application/json'
    );
    expect(JSON.parse(calls[0].init?.body as string)).toEqual({
      asTemplate: true,
      sourceUrl: 'https://github.com/org/repo/tree/main/bundle',
      dryRun: true,
    });

    await executeImportBundleFromUrl('https://github.com/org/repo/tree/main/bundle', {
      expectedDigest: 'sha256:111122223333',
      expectedSourceCommit: 'deadbeef00112233445566778899aabbccddeeff',
    });
    expect(JSON.parse(calls[1].init?.body as string)).toEqual({
      sourceUrl: 'https://github.com/org/repo/tree/main/bundle',
      dryRun: false,
      expectedDigest: 'sha256:111122223333',
      expectedSourceCommit: 'deadbeef00112233445566778899aabbccddeeff',
    });

    const file = new File([new Uint8Array([0x1f, 0x8b])], 'demo.scion-project.tgz', {
      type: 'application/gzip',
    });
    await executeImportBundle(file, {
      sourceUrl: 'https://should-not-leak.example.com',
      expectedSourceCommit: 'should-not-leak',
      expectedDigest: 'sha256:111122223333',
    });
    const form = calls[2].init?.body as FormData;
    expect(form).toBeInstanceOf(FormData);
    expect(JSON.parse(form.get('request') as string)).toEqual({
      dryRun: false,
      expectedDigest: 'sha256:111122223333',
    });
  });
});

describe('scion-project-import-panel remote URL mode', () => {
  const originalFetch = globalThis.fetch;
  let el: ScionProjectImportPanel;
  let lastState: ImportPanelStateDetail | null;

  const makePlan = (overrides: Partial<ImportPlan> = {}): ImportPlan => ({
    digest: 'sha256:abcdef0123456789',
    sourceCommit: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b',
    name: 'Remote Team',
    slug: 'remote-team',
    manifest: {
      apiVersion: 'scion.dev/v1alpha1',
      name: 'remote-team',
      displayName: 'Remote Team',
      version: '1.0.0',
      templateCount: 1,
    },
    project: {
      workspace: { mode: 'git', gitRemote: 'https://github.com/org/app.git' },
    },
    items: [{ id: 'template/coder', kind: 'template', slug: 'coder', mode: 'full' }],
    conflicts: [],
    acknowledgements: [],
    warnings: [],
    ...overrides,
  });

  const switchSourceMode = async (mode: 'file' | 'url') => {
    const group = el.shadowRoot?.querySelector('[data-import-source-mode]') as HTMLElement & {
      value: string;
    };
    group.value = mode;
    group.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;
  };

  const setUrlAndInspect = async (url: string) => {
    const input = el.shadowRoot?.querySelector('[data-bundle-url-input]') as HTMLElement & {
      value: string;
    };
    input.value = url;
    input.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    const inspectBtn = el.shadowRoot?.querySelector('[data-bundle-url-inspect]') as HTMLElement;
    inspectBtn.click();
  };

  beforeEach(() => {
    lastState = null;
    el = document.createElement('scion-project-import-panel') as ScionProjectImportPanel;
    el.addEventListener('import-state-change', (e: Event) => {
      lastState = (e as CustomEvent<ImportPanelStateDetail>).detail;
    });
    document.body.appendChild(el);
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
    el.remove();
  });

  it('runs JSON dry-run for sourceUrl and pins expectedSourceCommit and expectedDigest', async () => {
    const requests: Array<Record<string, unknown>> = [];
    globalThis.fetch = vi
      .fn()
      .mockImplementation((_input: RequestInfo | URL, init?: RequestInit) => {
        requests.push(JSON.parse(init?.body as string) as Record<string, unknown>);
        return Promise.resolve(
          new Response(JSON.stringify(makePlan()), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }) as typeof fetch;

    await el.updateComplete;
    await switchSourceMode('url');

    expect(el.shadowRoot?.querySelector('[data-bundle-url-input]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-bundle-dropzone]')).toBeNull();
    expect(lastState?.canSubmit).toBe(false);

    const url = 'https://github.com/org/templates/tree/main/remote-team';
    await setUrlAndInspect(url);

    await vi.waitFor(() => {
      expect(lastState?.canSubmit).toBe(true);
    });

    expect(requests).toEqual([{ dryRun: true, sourceUrl: url }]);
    expect(lastState?.file).toBeNull();
    expect(lastState?.sourceUrl).toBe(url);
    expect(lastState?.request).toMatchObject({
      sourceUrl: url,
      expectedDigest: 'sha256:abcdef0123456789',
      expectedSourceCommit: '9f86d081884c7d659a2feaa0c55ad015a3bf4f1b',
    });
    expect(el.shadowRoot?.querySelector('[data-bundle-source-commit]')?.textContent).toContain(
      '9f86d081884c'
    );
  });

  it('omits expectedSourceCommit when dry-run returns no sourceCommit (non-SCM URL)', async () => {
    globalThis.fetch = vi.fn().mockResolvedValue(
      new Response(JSON.stringify(makePlan({ sourceCommit: undefined })), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    ) as typeof fetch;

    await el.updateComplete;
    await switchSourceMode('url');
    await setUrlAndInspect('https://releases.example.com/remote-team.scion-project.tgz');

    await vi.waitFor(() => {
      expect(lastState?.canSubmit).toBe(true);
    });

    expect(lastState?.request.expectedDigest).toBe('sha256:abcdef0123456789');
    expect(lastState?.request.expectedSourceCommit).toBeUndefined();
    expect(el.shadowRoot?.querySelector('[data-bundle-source-commit]')).toBeNull();
  });

  it('validates URL locally before fetching and surfaces backend errors cleanly', async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          error: {
            code: 'invalid_request',
            message: 'import source host "evil.example.com" is not allowed by Hub policy',
          },
        }),
        { status: 400, headers: { 'Content-Type': 'application/json' } }
      )
    );
    globalThis.fetch = fetchMock as typeof fetch;

    await el.updateComplete;
    await switchSourceMode('url');
    await setUrlAndInspect('not-a-valid-url');

    expect(fetchMock).not.toHaveBeenCalled();
    expect(el.shadowRoot?.querySelector('[data-bundle-url-error]')?.textContent).toContain(
      'https://'
    );
    expect(lastState?.canSubmit).toBe(false);

    await setUrlAndInspect('https://evil.example.com/bundle.tgz');

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-alert[variant="danger"]')?.textContent).toContain(
        'not allowed by Hub policy'
      );
    });
    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.sourceUrl).toBeNull();
  });

  it('isolates state when editing an inspected URL or switching between URL and file modes', async () => {
    globalThis.fetch = vi.fn().mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify(makePlan()), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      )
    ) as typeof fetch;

    await el.updateComplete;
    await switchSourceMode('url');
    await setUrlAndInspect('https://github.com/org/templates/tree/main/remote-team');

    await vi.waitFor(() => {
      expect(lastState?.canSubmit).toBe(true);
    });

    // Editing URL invalidates stale inspection plan
    const input = el.shadowRoot?.querySelector('[data-bundle-url-input]') as HTMLElement & {
      value: string;
    };
    input.value = 'https://github.com/org/templates/tree/main/other-bundle';
    input.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.plan).toBeNull();
    expect(lastState?.sourceUrl).toBeNull();
    expect(lastState?.request.sourceUrl).toBeUndefined();
    expect(lastState?.request.expectedSourceCommit).toBeUndefined();

    // Re-inspect then switch to file mode -> URL state and commit pin are cleared
    await setUrlAndInspect('https://github.com/org/templates/tree/main/other-bundle');
    await vi.waitFor(() => {
      expect(lastState?.canSubmit).toBe(true);
    });

    await switchSourceMode('file');
    expect(el.shadowRoot?.querySelector('[data-bundle-dropzone]')).toBeTruthy();
    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.file).toBeNull();
    expect(lastState?.sourceUrl).toBeNull();
    expect(lastState?.plan).toBeNull();
    expect(lastState?.request.sourceUrl).toBeUndefined();
    expect(lastState?.request.expectedSourceCommit).toBeUndefined();
  });
});

describe('scion-project-import-panel compact sections and consent surface', () => {
  const originalFetch = globalThis.fetch;
  let el: ScionProjectImportPanel;
  let lastState: ImportPanelStateDetail | null;

  const makeCompactPlan = (overrides: Partial<ImportPlan> = {}): ImportPlan => ({
    digest: 'sha256:compact0123456789',
    name: 'Compact App',
    slug: 'compact-app',
    readme:
      '# Compact App\n\nLine 1.\n\nLine 2.\n\nLine 3.\n\nLine 4.\n\nLine 5.\n\nLine 6.\n\nLine 7.\n\nLine 8.',
    manifest: {
      apiVersion: 'scion.dev/v1alpha1',
      name: 'compact-app',
      displayName: 'Compact App',
      version: '1.0.0',
      templateCount: 2,
    },
    project: {
      workspace: { mode: 'git', gitRemote: 'https://github.com/org/compact.git' },
    },
    items: [
      { id: 'template/default', kind: 'template', slug: 'default', mode: 'full' },
      { id: 'template/coder', kind: 'template', slug: 'coder', mode: 'full' },
      { id: 'skill/lint', kind: 'skill', slug: 'lint', mode: 'full' },
    ],
    conflicts: [
      {
        itemId: 'template/default',
        kind: 'template',
        slug: 'default',
        reason: 'Shadows global template "default"',
      },
      {
        itemId: 'template/coder',
        kind: 'template',
        slug: 'coder',
        reason: 'Shadows global template "coder"',
      },
      {
        itemId: 'skill/lint',
        kind: 'skill',
        slug: 'lint',
        reason: 'Shadows global skill "lint"',
      },
    ],
    acknowledgements: [
      {
        itemId: 'pre-start-hook/setup',
        kind: 'pre_start_hook',
        title: 'Pre-start hook: setup',
        script: '#!/usr/bin/env bash\necho setup\n',
        sha256: 'aaaa1111bbbb2222',
      },
      {
        itemId: 'skill/lint',
        kind: 'skill_scripts',
        title: 'Skill scripts: lint',
        description: 'Executable helper scripts inside skill.',
        files: ['scripts/run-lint.sh'],
      },
    ],
    warnings: [],
    ...overrides,
  });

  const loadPlan = async (plan: ImportPlan) => {
    globalThis.fetch = vi.fn().mockResolvedValue(
      new Response(JSON.stringify(plan), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    ) as typeof fetch;

    await el.updateComplete;
    const group = el.shadowRoot?.querySelector('[data-import-source-mode]') as HTMLElement & {
      value: string;
    };
    group.value = 'url';
    group.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    const input = el.shadowRoot?.querySelector('[data-bundle-url-input]') as HTMLElement & {
      value: string;
    };
    input.value = 'https://github.com/org/templates/tree/main/compact-app';
    input.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-bundle-url-inspect]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(lastState?.plan).toEqual(plan);
    });
    await el.updateComplete;
  };

  beforeEach(() => {
    lastState = null;
    el = document.createElement('scion-project-import-panel') as ScionProjectImportPanel;
    el.addEventListener('import-state-change', (e: Event) => {
      lastState = (e as CustomEvent<ImportPanelStateDetail>).detail;
    });
    document.body.appendChild(el);
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
    el.remove();
  });

  it('collapses Contents to Import, Conflicts, and Executable Content by default with accurate summaries', async () => {
    await loadPlan(makeCompactPlan());

    const contentsDetails = el.shadowRoot?.querySelector('[data-import-contents-details]');
    expect(contentsDetails).toBeTruthy();
    expect(contentsDetails?.hasAttribute('open')).toBe(false);
    expect(el.shadowRoot?.querySelector('[data-import-contents-summary]')?.textContent).toContain(
      '3 of 3'
    );

    const conflictsDetails = el.shadowRoot?.querySelector('[data-import-conflicts-details]');
    expect(conflictsDetails).toBeTruthy();
    expect(conflictsDetails?.hasAttribute('open')).toBe(false);
    const conflictsSummary = el.shadowRoot?.querySelector('[data-import-conflicts-summary]');
    expect(conflictsSummary?.textContent).toContain('Conflicts (3)');
    expect(conflictsSummary?.textContent).toContain('3 need a decision');

    const execDetails = el.shadowRoot?.querySelector('[data-import-executable-details]');
    expect(execDetails).toBeTruthy();
    expect(execDetails?.hasAttribute('open')).toBe(false);
    const execSummary = el.shadowRoot?.querySelector('[data-import-executable-summary]');
    expect(execSummary?.textContent).toContain('Executable & Instruction Content (2 items)');
  });

  it('keeps executable acknowledgement visible outside the collapsed disclosure, preserves danger styling, and gates submission', async () => {
    await loadPlan(makeCompactPlan());

    const execCard = el.shadowRoot?.querySelector('[data-import-executable]');
    const execDetails = el.shadowRoot?.querySelector('[data-import-executable-details]');
    const execSummary = el.shadowRoot?.querySelector('[data-import-executable-summary]');
    const badge = el.shadowRoot?.querySelector('[data-import-executable-badge]');
    const ackCheckbox = el.shadowRoot?.querySelector(
      '[data-ack-executable-checkbox]'
    ) as HTMLElement & { checked: boolean };

    // Danger styling and Review required badge remain on the collapsed summary
    expect(execCard?.classList.contains('exec-card')).toBe(true);
    expect(execSummary?.classList.contains('danger-head')).toBe(true);
    expect(badge?.getAttribute('variant')).toBe('danger');
    expect(badge?.textContent?.trim()).toBe('Review required');

    // Acknowledgement checkbox is outside the collapsed sl-details and unchecked by default
    expect(execDetails?.hasAttribute('open')).toBe(false);
    expect(ackCheckbox).toBeTruthy();
    expect(execDetails?.contains(ackCheckbox)).toBe(false);
    expect(execCard?.contains(ackCheckbox)).toBe(true);
    expect(ackCheckbox.hasAttribute('checked')).toBe(false);
    expect(ackCheckbox.textContent).toContain(
      'I have reviewed the scripts and instructions in this template'
    );

    // Creation is gated while collapsed until acknowledged
    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.blockReason).toContain('Acknowledge executable content');
    expect(lastState?.request.acknowledgeExecutableContent).toBeUndefined();

    // Checking acknowledgement while disclosure stays collapsed enables submission
    ackCheckbox.checked = true;
    ackCheckbox.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(execDetails?.hasAttribute('open')).toBe(false);
    expect(lastState?.canSubmit).toBe(true);
    expect(lastState?.request.acknowledgeExecutableContent).toBe(true);
  });

  it('keeps acknowledged and canSubmit unchanged when toggling executable disclosure via sl-show and sl-hide', async () => {
    await loadPlan(makeCompactPlan());

    const execDetails = el.shadowRoot?.querySelector(
      '[data-import-executable-details]'
    ) as HTMLElement;
    const ackCheckbox = el.shadowRoot?.querySelector(
      '[data-ack-executable-checkbox]'
    ) as HTMLElement & { checked: boolean };

    expect(execDetails.hasAttribute('open')).toBe(false);
    expect(ackCheckbox.hasAttribute('checked')).toBe(false);
    expect(lastState?.canSubmit).toBe(false);

    // Expanding executable disclosure must not auto-check acknowledgement or unblock submission
    execDetails.dispatchEvent(new CustomEvent('sl-show', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(execDetails.hasAttribute('open')).toBe(true);
    expect(ackCheckbox.hasAttribute('checked')).toBe(false);
    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.request.acknowledgeExecutableContent).toBeUndefined();

    // Collapsing executable disclosure keeps acknowledgement unchecked and submission blocked
    execDetails.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(execDetails.hasAttribute('open')).toBe(false);
    expect(ackCheckbox.hasAttribute('checked')).toBe(false);
    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.request.acknowledgeExecutableContent).toBeUndefined();

    // After acknowledging, toggling sl-show and sl-hide preserves acknowledged and canSubmit
    ackCheckbox.checked = true;
    ackCheckbox.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(lastState?.canSubmit).toBe(true);

    execDetails.dispatchEvent(new CustomEvent('sl-show', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(execDetails.hasAttribute('open')).toBe(true);
    expect(ackCheckbox.hasAttribute('checked')).toBe(true);
    expect(lastState?.canSubmit).toBe(true);

    execDetails.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(execDetails.hasAttribute('open')).toBe(false);
    expect(ackCheckbox.hasAttribute('checked')).toBe(true);
    expect(lastState?.canSubmit).toBe(true);
  });

  it('computes executable summary count and danger badge from the full mixed acknowledgement list', async () => {
    const mixedAcks = [
      ...Array.from({ length: 4 }, (_, i) => ({
        itemId: `pre-start-hook/h${i + 1}`,
        kind: 'pre_start_hook',
        title: `Hook ${i + 1}`,
        script: `echo hook-${i + 1}`,
        sha256: `hash${i + 1}`,
      })),
      ...Array.from({ length: 5 }, (_, i) => ({
        itemId: `skill/s${i + 1}`,
        kind: 'skill_scripts',
        title: `Skill scripts ${i + 1}`,
        files: [`scripts/s${i + 1}.sh`],
      })),
      ...Array.from({ length: 3 }, (_, i) => ({
        itemId: `template/t${i + 1}`,
        kind: 'agent_instructions',
        title: `Agent instructions ${i + 1}`,
        files: [`AGENTS-${i + 1}.md`],
      })),
    ];

    await loadPlan(makeCompactPlan({ acknowledgements: mixedAcks }));

    const execSummary = el.shadowRoot?.querySelector('[data-import-executable-summary]');
    const badge = el.shadowRoot?.querySelector('[data-import-executable-badge]');
    expect(execSummary?.textContent).toContain('Executable & Instruction Content (12 items)');
    expect(badge?.getAttribute('variant')).toBe('danger');
    expect(badge?.textContent?.trim()).toBe('Review required');

    // Single non-hook item still shows full count (1 item) and danger badge
    await loadPlan(
      makeCompactPlan({
        acknowledgements: [
          {
            itemId: 'template/only',
            kind: 'agent_instructions',
            title: 'Agent instructions',
            files: ['AGENTS.md'],
          },
        ],
      })
    );
    expect(el.shadowRoot?.querySelector('[data-import-executable-summary]')?.textContent).toContain(
      'Executable & Instruction Content (1 item)'
    );
    expect(
      el.shadowRoot?.querySelector('[data-import-executable-badge]')?.getAttribute('variant')
    ).toBe('danger');
  });

  it('renders a short README without bottom fade or Read all… button when content fits', async () => {
    // HappyDOM does not compute CSS layout geometry; stub scrollHeight/clientHeight to simulate a short README fitting inside the 9rem box.
    vi.spyOn(HTMLElement.prototype, 'scrollHeight', 'get').mockReturnValue(60);
    vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockReturnValue(144);

    await loadPlan(makeCompactPlan({ readme: '# Short README\n\nOne concise line.' }));

    expect(el.shadowRoot?.querySelector('[data-readme-details]')).toBeNull();
    const readmeHost = el.shadowRoot?.querySelector('[data-readme-host]');
    expect(readmeHost).toBeTruthy();

    await vi.waitFor(() => {
      expect(readmeHost?.textContent).toContain('Short README');
    });
    await el.updateComplete;

    expect(readmeHost?.classList.contains('is-collapsed')).toBe(true);
    expect(readmeHost?.classList.contains('has-overflow')).toBe(false);
    expect(el.shadowRoot?.querySelector('[data-readme-toggle]')).toBeNull();
  });

  it('shows an overflowing README in a height-bounded box (not sl-details) with fade and reveals full text in place on Read all…', async () => {
    // HappyDOM does not compute CSS layout geometry; stub scrollHeight > clientHeight to simulate an overflowing README.
    vi.spyOn(HTMLElement.prototype, 'scrollHeight', 'get').mockReturnValue(420);
    vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockReturnValue(144);

    await loadPlan(makeCompactPlan());

    // Must not use sl-details for README
    expect(el.shadowRoot?.querySelector('[data-readme-details]')).toBeNull();
    const readmeHost = el.shadowRoot?.querySelector('[data-readme-host]');
    expect(readmeHost).toBeTruthy();
    expect(readmeHost?.closest('sl-details')).toBeNull();

    await vi.waitFor(() => {
      expect(readmeHost?.textContent).toContain('Compact App');
    });
    await el.updateComplete;

    // Bounded with fade by default, not expanded
    expect(readmeHost?.classList.contains('is-collapsed')).toBe(true);
    expect(readmeHost?.classList.contains('has-overflow')).toBe(true);
    expect(readmeHost?.classList.contains('is-expanded')).toBe(false);

    const toggleBtn = el.shadowRoot?.querySelector('[data-readme-toggle]') as HTMLButtonElement;
    expect(toggleBtn).toBeTruthy();
    expect(toggleBtn.textContent?.trim()).toBe('Read all…');
    expect(toggleBtn.getAttribute('aria-expanded')).toBe('false');

    // Clicking Read all… reveals full text in place and removes fade
    toggleBtn.click();
    await el.updateComplete;

    expect(readmeHost?.classList.contains('is-collapsed')).toBe(false);
    expect(readmeHost?.classList.contains('has-overflow')).toBe(false);
    expect(readmeHost?.classList.contains('is-expanded')).toBe(true);
    expect(toggleBtn.textContent?.trim()).toBe('Show less');
    expect(toggleBtn.getAttribute('aria-expanded')).toBe('true');

    // Clicking Show less bounds it again with fade
    toggleBtn.click();
    await el.updateComplete;

    expect(readmeHost?.classList.contains('is-collapsed')).toBe(true);
    expect(readmeHost?.classList.contains('has-overflow')).toBe(true);
    expect(toggleBtn.textContent?.trim()).toBe('Read all…');
    expect(toggleBtn.getAttribute('aria-expanded')).toBe('false');
  });

  it('updates the conflicts needs-a-decision count as choices are made and flags invalid renames', async () => {
    await loadPlan(makeCompactPlan({ acknowledgements: [] }));

    const decisionBadge = () =>
      el.shadowRoot?.querySelector('[data-import-conflicts-decision-count]');
    expect(decisionBadge()?.textContent?.trim()).toBe('3 need a decision');
    expect(decisionBadge()?.getAttribute('variant')).toBe('warning');

    // Decide first conflict with Skip -> 2 need a decision
    (
      el.shadowRoot?.querySelector('[data-conflict-skip-btn="template/default"]') as HTMLElement
    ).click();
    await el.updateComplete;
    expect(decisionBadge()?.textContent?.trim()).toBe('2 need a decision');

    // Decide second conflict with Rename -> 1 needs a decision
    (
      el.shadowRoot?.querySelector('[data-conflict-rename-btn="template/coder"]') as HTMLElement
    ).click();
    await el.updateComplete;
    expect(decisionBadge()?.textContent?.trim()).toBe('1 needs a decision');

    // Negative case: invalid rename slug re-flags conflict as needing a decision and blocks submit
    const renameInput = el.shadowRoot?.querySelector(
      '[data-conflict-rename-input="template/coder"]'
    ) as HTMLElement & { value: string };
    renameInput.value = 'INVALID SLUG!';
    renameInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(decisionBadge()?.textContent?.trim()).toBe('2 need a decision');
    expect(lastState?.canSubmit).toBe(false);

    // Fix rename slug and decide third conflict -> 0 need a decision (All decided)
    renameInput.value = 'coder-custom';
    renameInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(decisionBadge()?.textContent?.trim()).toBe('1 needs a decision');

    (el.shadowRoot?.querySelector('[data-conflict-skip-btn="skill/lint"]') as HTMLElement).click();
    await el.updateComplete;
    expect(decisionBadge()?.textContent?.trim()).toBe('All decided');
    expect(decisionBadge()?.getAttribute('variant')).toBe('success');
    expect(lastState?.canSubmit).toBe(true);
  });

  it('renders a danger Validation failed badge instead of Valid bundle when plan.violations is non-empty', async () => {
    await loadPlan(
      makeCompactPlan({
        conflicts: [],
        acknowledgements: [],
        violations: [
          {
            itemId: 'project/workspace',
            code: 'validation_error',
            message: 'workspace mode "git" requires a git remote',
          },
        ],
      })
    );

    const badge = el.shadowRoot?.querySelector('[data-import-validity-badge]');
    expect(badge?.getAttribute('variant')).toBe('danger');
    expect(badge?.textContent?.trim()).toBe('Validation failed');
    expect(badge?.textContent).not.toContain('Valid bundle');
    expect(el.shadowRoot?.querySelector('[data-import-violations]')?.textContent).toContain(
      'workspace mode "git" requires a git remote'
    );
    expect(lastState?.canSubmit).toBe(false);
  });

  it('defaults unspecified workspace mode to shared so preview agrees with create, and requires a remote if switched to git', async () => {
    await loadPlan(
      makeCompactPlan({
        conflicts: [],
        acknowledgements: [],
        project: {},
      })
    );

    const modeSelect = el.shadowRoot?.querySelector(
      '[data-import-workspace-mode]'
    ) as HTMLElement & {
      value: string;
    };
    expect(modeSelect.value).toBe('shared');
    expect(lastState?.canSubmit).toBe(true);
    expect(lastState?.request.workspaceMode).toBe('shared');
    expect(lastState?.request.gitRemote).toBeUndefined();
    expect(el.shadowRoot?.querySelector('[data-import-git-remote]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-import-validity-badge]')?.getAttribute('variant')
    ).toBe('success');
    expect(el.shadowRoot?.querySelector('[data-import-validity-badge]')?.textContent?.trim()).toBe(
      'Valid bundle'
    );

    // Switching to git mode without a remote blocks submit and flags the required remote.
    modeSelect.value = 'git';
    modeSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.blockReason).toContain('Git remote URL');

    const badge = el.shadowRoot?.querySelector('[data-import-validity-badge]');
    expect(badge?.getAttribute('variant')).toBe('warning');
    expect(badge?.textContent?.trim()).toBe('Git remote required');

    const remoteInput = el.shadowRoot?.querySelector('[data-import-git-remote]') as HTMLElement & {
      value: string;
    };
    expect(remoteInput.getAttribute('label')).toBe('Git Remote URL');
    expect(remoteInput.hasAttribute('required')).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-import-git-remote-error]')?.textContent).toContain(
      'Required for git workspace mode'
    );

    // Entering a git remote satisfies validation and switches badge to Valid bundle.
    remoteInput.value = 'https://github.com/acme/repo.git';
    remoteInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastState?.canSubmit).toBe(true);
    expect(lastState?.request.gitRemote).toBe('https://github.com/acme/repo.git');
    expect(el.shadowRoot?.querySelector('[data-import-git-remote-error]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-import-validity-badge]')?.getAttribute('variant')
    ).toBe('success');
    expect(el.shadowRoot?.querySelector('[data-import-validity-badge]')?.textContent?.trim()).toBe(
      'Valid bundle'
    );

    // Switching to a non-git mode omits the stale gitRemote from the request.
    modeSelect.value = 'empty-per-agent';
    modeSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastState?.canSubmit).toBe(true);
    expect(lastState?.request.workspaceMode).toBe('empty-per-agent');
    expect(lastState?.request.gitRemote).toBeUndefined();
  });

  it('blocks empty-per-agent and flags Validation failed when the bundle already defines a gitRemote', async () => {
    await loadPlan(
      makeCompactPlan({
        conflicts: [],
        acknowledgements: [],
        project: {
          workspace: {
            mode: 'unspecified',
            gitRemote: 'https://github.com/acme/bundle-repo.git',
          },
        },
      })
    );

    const modeSelect = el.shadowRoot?.querySelector(
      '[data-import-workspace-mode]'
    ) as HTMLElement & {
      value: string;
    };
    // Default shared mode is valid even with a bundle gitRemote.
    expect(modeSelect.value).toBe('shared');
    expect(lastState?.canSubmit).toBe(true);
    expect(
      el.shadowRoot?.querySelector('[data-import-validity-badge]')?.getAttribute('variant')
    ).toBe('success');

    // Switching to empty-per-agent when bundle defines a gitRemote disagrees with server rules -> block & flag.
    modeSelect.value = 'empty-per-agent';
    modeSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastState?.canSubmit).toBe(false);
    expect(lastState?.blockReason).toContain('only valid for non-git projects');
    const badge = el.shadowRoot?.querySelector('[data-import-validity-badge]');
    expect(badge?.getAttribute('variant')).toBe('danger');
    expect(badge?.textContent?.trim()).toBe('Validation failed');
    expect(
      el.shadowRoot?.querySelector('[data-import-workspace-mode-error]')?.textContent
    ).toContain('https://github.com/acme/bundle-repo.git');

    // Switching to git mode uses the bundle's gitRemote and unblocks submit.
    modeSelect.value = 'git';
    modeSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastState?.canSubmit).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-import-workspace-mode-error]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-import-validity-badge]')?.getAttribute('variant')
    ).toBe('success');
  });
});

describe('ProjectImportError structured details', () => {
  const originalFetch = globalThis.fetch;

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
  });

  it('preserves details.violations, conflicts, and acknowledgements from import API errors', async () => {
    globalThis.fetch = vi.fn().mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          error: {
            code: 'validation_error',
            message: 'Bundle failed validation checks',
            details: {
              violations: [
                {
                  itemId: 'project/workspace',
                  code: 'validation_error',
                  message: 'workspace mode "git" requires a git remote',
                },
              ],
            },
          },
        }),
        { status: 422, headers: { 'Content-Type': 'application/json' } }
      )
    ) as typeof fetch;

    let caught: unknown;
    try {
      await executeImportApplication({
        sourceUrl: 'https://github.com/scion-frontiers/agent-team',
        workspaceMode: 'git',
        application: { bind: true },
      });
    } catch (err) {
      caught = err;
    }

    expect(caught).toBeInstanceOf(ProjectImportError);
    const importErr = caught as ProjectImportError;
    expect(importErr.message).toBe('Bundle failed validation checks');
    expect(importErr.code).toBe('validation_error');
    expect(importErr.violations).toEqual([
      {
        itemId: 'project/workspace',
        code: 'validation_error',
        message: 'workspace mode "git" requires a git remote',
      },
    ]);
    expect(formatProjectImportErrorItems(importErr)).toEqual([
      {
        itemId: 'project/workspace',
        message: 'workspace mode "git" requires a git remote',
      },
    ]);

    globalThis.fetch = vi.fn().mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          error: {
            code: 'import_conflicts',
            message: 'Bundle contains unresolved naming conflicts',
            details: {
              conflicts: [
                {
                  itemId: 'template/coder',
                  kind: 'template',
                  slug: 'coder',
                  reason: 'Shadows global template "coder"',
                },
              ],
              acknowledgements: [
                {
                  itemId: 'pre-start-hook/setup',
                  kind: 'pre_start_hook',
                  title: 'Pre-start hook: setup',
                },
              ],
            },
          },
        }),
        { status: 409, headers: { 'Content-Type': 'application/json' } }
      )
    ) as typeof fetch;

    let conflictCaught: unknown;
    try {
      await executeImportBundleFromUrl('https://github.com/org/repo', {});
    } catch (err) {
      conflictCaught = err;
    }

    expect(conflictCaught).toBeInstanceOf(ProjectImportError);
    expect(formatProjectImportErrorItems(conflictCaught)).toEqual([
      { itemId: 'template/coder', message: 'Shadows global template "coder"' },
      {
        itemId: 'pre-start-hook/setup',
        message: 'Pre-start hook: setup requires acknowledgement',
      },
    ]);
  });
});
