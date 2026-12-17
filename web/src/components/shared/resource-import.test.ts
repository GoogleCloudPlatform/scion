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

import { afterEach, describe, expect, it } from 'vitest';
import {
  SCM_MULTI_PROVIDER_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import './resource-import.js';
import type { ScionResourceImport } from './resource-import.js';

async function mount(props: Partial<ScionResourceImport> = {}): Promise<ScionResourceImport> {
  const el = document.createElement('scion-resource-import') as ScionResourceImport;
  el.canImport = true;
  Object.assign(el, props);
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

async function setSource(el: ScionResourceImport, value: string): Promise<void> {
  const input = el.shadowRoot?.querySelector('sl-input') as HTMLElement & { value: string };
  input.value = value;
  input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
  await el.updateComplete;
}

afterEach(() => {
  document.body.replaceChildren();
  delete window.__SCION_FEATURES__;
  resetServerFlagStateForTests();
});

describe('scion-resource-import multi-provider presentation', () => {
  it('keeps GitHub-only placeholder, hint, and icon when scm.multi_provider is off', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, false);
    const el = await mount({ kind: 'template' });

    const input = el.shadowRoot?.querySelector('sl-input');
    expect(input?.getAttribute('placeholder')).toContain('github.com');
    expect(input?.querySelector('sl-icon[slot="prefix"]')?.getAttribute('name')).toBe('github');
    expect(el.shadowRoot?.querySelector('.hint')?.textContent).toContain('GitHub URL');

    // Even when a GitLab URL is entered, icon stays github while flag is off.
    await setSource(el, 'https://gitlab.com/grp/repo/-/tree/main/.scion/templates');
    expect(input?.querySelector('sl-icon[slot="prefix"]')?.getAttribute('name')).toBe('github');
  });

  it('uses provider-neutral placeholder, hint, and detected provider icon when scm.multi_provider is on', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    const el = await mount({ kind: 'template' });

    const input = el.shadowRoot?.querySelector('sl-input');
    expect(input?.getAttribute('placeholder')).not.toContain('github.com');
    expect(el.shadowRoot?.querySelector('.hint')?.textContent).toContain(
      'GitHub, GitLab, Azure DevOps, or Bitbucket'
    );
    // Empty input uses the generic git icon.
    expect(input?.querySelector('sl-icon[slot="prefix"]')?.getAttribute('name')).toBe('git');

    const cases: Array<[string, string]> = [
      ['https://github.com/acme/repo/tree/main/.scion/templates', 'github'],
      ['https://gitlab.com/grp/sub/repo/-/tree/main/.scion/templates', 'gitlab'],
      ['https://dev.azure.com/acme/proj/_git/repo?path=/.scion/templates', 'microsoft'],
      ['https://acme.visualstudio.com/proj/_git/repo', 'microsoft'],
      ['https://bitbucket.org/ws/repo/src/main/.scion/templates', 'bucket'],
      ['https://git.internal.example/org/repo', 'git'],
    ];

    for (const [url, wantIcon] of cases) {
      await setSource(el, url);
      expect(
        input?.querySelector('sl-icon[slot="prefix"]')?.getAttribute('name'),
        `icon for ${url}`
      ).toBe(wantIcon);
    }
  });
});

describe('scion-resource-import form order and action state', () => {
  it('renders source choice, input, hint, then Import button when allowWorkspace is true', async () => {
    const el = await mount({ kind: 'template', scope: 'project', allowWorkspace: true });

    const radio = el.shadowRoot?.querySelector('sl-radio-group');
    const input = el.shadowRoot?.querySelector('sl-input');
    const hint = el.shadowRoot?.querySelector('.hint');
    const button = el.shadowRoot?.querySelector('sl-button');

    expect(radio).toBeTruthy();
    expect(input).toBeTruthy();
    expect(hint).toBeTruthy();
    expect(button).toBeTruthy();
    expect(button?.textContent).toContain('Import Templates');

    expect(radio!.compareDocumentPosition(input!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(input!.compareDocumentPosition(hint!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(hint!.compareDocumentPosition(button!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('renders input, hint, then Import button without radio group when allowWorkspace is false', async () => {
    const el = await mount({ kind: 'harness-config', scope: 'global', allowWorkspace: false });

    const radio = el.shadowRoot?.querySelector('sl-radio-group');
    const input = el.shadowRoot?.querySelector('sl-input');
    const hint = el.shadowRoot?.querySelector('.hint');
    const button = el.shadowRoot?.querySelector('sl-button');

    expect(radio).toBeNull();
    expect(input).toBeTruthy();
    expect(hint).toBeTruthy();
    expect(button).toBeTruthy();
    expect(button?.textContent).toContain('Import Harness Configs');

    expect(input!.compareDocumentPosition(hint!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(hint!.compareDocumentPosition(button!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('keeps Import button disabled in URL mode until a source URL is entered, and enables it in workspace mode', async () => {
    const el = await mount({ kind: 'template', scope: 'project', allowWorkspace: true });

    const button = el.shadowRoot?.querySelector('sl-button');
    expect(button?.hasAttribute('disabled')).toBe(true);

    await setSource(el, 'https://github.com/acme/repo/tree/main/.scion/templates');
    expect(button?.hasAttribute('disabled')).toBe(false);

    const radio = el.shadowRoot?.querySelector('sl-radio-group') as HTMLElement & { value: string };
    radio.value = 'workspace';
    radio.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(button?.hasAttribute('disabled')).toBe(false);
  });

  it('renders nothing when canImport is false', async () => {
    const el = await mount({ canImport: false });

    expect(el.shadowRoot?.querySelector('sl-input')).toBeNull();
    expect(el.shadowRoot?.querySelector('sl-button')).toBeNull();
  });
});
