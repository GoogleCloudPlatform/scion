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

import { describe, it, expect, beforeAll, afterEach, vi } from 'vitest';

type ConfigHost = HTMLElement & {
  updateComplete: Promise<unknown>;
  populateForm(data: Record<string, unknown>): void;
  buildLayer1Payload(): Record<string, unknown>;
  buildSavePayload(): Record<string, unknown>;
  settingsTier: 'db' | 'file';
  loading: boolean;
  activeTab: string;
  homeStorageHomes: string;
  homeStorageLeaf: string;
  homeStorageStopGraceSeconds: number;
  homeStorageTerminationWaitSeconds: number;
  homeStorageSkeletonMaxBytes: number;
  layer1Baseline: Record<string, unknown> | null;
  sectionKoanfPaths: Record<string, string[]> | null;
  loadedRevisions: Record<string, number>;
};

describe('admin server config Agent Home Storage card', () => {
  beforeAll(async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        )
      )
    );
    await import('./admin-server-config.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  async function mount(
    data: Record<string, unknown>,
    revisions: Record<string, number> = {}
  ): Promise<ConfigHost> {
    const el = document.createElement('scion-page-admin-server-config') as ConfigHost;
    document.body.appendChild(el);
    el.loading = false;
    el.activeTab = 'data';
    el.settingsTier = 'db';
    el.populateForm(data);
    el.sectionKoanfPaths = {};
    el.layer1Baseline = el.buildLayer1Payload();
    el.loadedRevisions = revisions;
    await el.updateComplete;
    return el;
  }

  it('hides the card when hub is not eligible and no home_storage is stored', async () => {
    const el = await mount({
      settings_tier: 'db',
      project_storage_homes_eligibility: { eligible: false, experiment_enabled: true },
    });
    expect(el.shadowRoot!.querySelector('[data-section="home-storage"]')).toBeNull();
  });

  it('renders controls and non-migration wording when hub is eligible', async () => {
    const el = await mount({
      settings_tier: 'db',
      project_storage_homes_eligibility: { eligible: true, experiment_enabled: true },
      home_storage: {
        homes: 'nfs',
        homes_options: {
          leaf: 'broker',
          stop_grace_seconds: 45,
          termination_wait_seconds: 20,
          skeleton_max_bytes: 1048576,
        },
      },
    });
    const section = el.shadowRoot!.querySelector('[data-section="home-storage"]');
    expect(section).not.toBeNull();
    const text = section!.textContent!.replace(/\s+/g, ' ');
    expect(text).toContain('home-storage.json');
    expect(text).toContain('no migration');
    expect(text).toContain('no restart required');

    expect(section!.querySelector('[data-field="home_storage.homes"]')?.getAttribute('value')).toBe(
      'nfs'
    );
    expect(
      section!
        .querySelector('[data-field="home_storage.homes_options.leaf"]')
        ?.getAttribute('value')
    ).toBe('broker');
    expect(
      section!
        .querySelector('[data-field="home_storage.homes_options.stop_grace_seconds"]')
        ?.getAttribute('value')
    ).toBe('45');
    expect(
      section!
        .querySelector('[data-field="home_storage.homes_options.termination_wait_seconds"]')
        ?.getAttribute('value')
    ).toBe('20');
    expect(
      section!
        .querySelector('[data-field="home_storage.homes_options.skeleton_max_bytes"]')
        ?.getAttribute('value')
    ).toBe('1048576');
    expect(section!.querySelector('[data-home-storage-window-warning]')).toBeNull();
  });

  it('shows warning and disables NFS option when hub.k8s_nfs_home is off', async () => {
    const el = await mount({
      settings_tier: 'db',
      project_storage_homes_eligibility: { eligible: true, experiment_enabled: false },
    });
    const section = el.shadowRoot!.querySelector('[data-section="home-storage"]')!;
    expect(section.querySelector('[data-home-storage-experiment-off]')).not.toBeNull();
    const nfsOption = section.querySelector('sl-option[value="nfs"]')!;
    expect(nfsOption.hasAttribute('disabled')).toBe(true);
  });

  it('shows inline warning when stop_grace_seconds + termination_wait_seconds >= 90', async () => {
    const el = await mount({
      settings_tier: 'db',
      project_storage_homes_eligibility: { eligible: true, experiment_enabled: true },
      home_storage: {
        homes: 'nfs',
        homes_options: { stop_grace_seconds: 60, termination_wait_seconds: 30 },
      },
    });
    const warn = el.shadowRoot!.querySelector('[data-home-storage-window-warning]');
    expect(warn).not.toBeNull();
    expect(warn!.textContent).toContain('90s');
  });

  it('omits home_storage from buildSavePayload when unchanged', async () => {
    const el = await mount(
      {
        settings_tier: 'db',
        project_storage_homes_eligibility: { eligible: true, experiment_enabled: true },
        home_storage: { homes: 'nfs' },
      },
      { home_storage: 3 }
    );
    const body = el.buildSavePayload();
    expect(body).not.toHaveProperty('home_storage');
    expect(body).not.toHaveProperty('expected_revisions');
  });

  it('sends edited home_storage with expected_revisions.home_storage', async () => {
    const el = await mount(
      {
        settings_tier: 'db',
        project_storage_homes_eligibility: { eligible: true, experiment_enabled: true },
      },
      {}
    );
    el.homeStorageHomes = 'nfs';
    el.homeStorageLeaf = 'broker';
    el.homeStorageStopGraceSeconds = 40;
    const body = el.buildSavePayload();
    expect(body.home_storage).toEqual({
      homes: 'nfs',
      homes_options: { leaf: 'broker', stop_grace_seconds: 40 },
    });
    expect(body.expected_revisions).toEqual({ home_storage: 0 });
  });

  it('sends home_storage: null when cleared back to inherit', async () => {
    const el = await mount(
      {
        settings_tier: 'db',
        project_storage_homes_eligibility: { eligible: true, experiment_enabled: true },
        home_storage: { homes: 'nfs', homes_options: { leaf: 'broker' } },
      },
      { home_storage: 5 }
    );
    el.homeStorageHomes = '';
    el.homeStorageLeaf = '';
    const body = el.buildSavePayload();
    expect(body.home_storage).toBeNull();
    expect(body.expected_revisions).toEqual({ home_storage: 5 });
  });
});
