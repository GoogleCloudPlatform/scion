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
  shortDigest,
  validateBundleSlug,
  type ChecklistItem,
} from '../../client/project-bundle.js';
import {
  buildChecklistItemHref,
  checklistDismissStorageKey,
  ScionProjectImportChecklistBanner,
} from './project-import-checklist-banner.js';
import './bundle-item-tree.js';
import type { ScionBundleItemTree, BundleTreeItem } from './bundle-item-tree.js';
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
