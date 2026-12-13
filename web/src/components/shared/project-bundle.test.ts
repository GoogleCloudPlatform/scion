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
  executeImportBundle,
  executeImportBundleFromUrl,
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
