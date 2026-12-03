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
import type { Project } from '../../shared/types.js';
import {
  SCM_MULTI_PROVIDER_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import './git-remote-display.js';
import type { ScionGitRemoteDisplay } from './git-remote-display.js';

const BASE: Project = {
  id: 'p-1',
  name: 'Project One',
  path: '',
  status: 'active',
  agentCount: 0,
  createdAt: '2026-01-01T00:00:00Z',
  updatedAt: '2026-01-01T00:00:00Z',
};

async function mount(project: Partial<Project>): Promise<ScionGitRemoteDisplay> {
  const el = document.createElement('scion-git-remote-display') as ScionGitRemoteDisplay;
  el.project = { ...BASE, ...project };
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

function text(el: ScionGitRemoteDisplay): string {
  return (el.shadowRoot?.textContent ?? '').replace(/\s+/g, ' ').trim();
}

afterEach(() => {
  document.body.replaceChildren();
  delete window.__SCION_FEATURES__;
  resetServerFlagStateForTests();
});

describe('scion-git-remote-display workspace mode', () => {
  it('shows "Empty directory per agent" for a non-git per-agent project', async () => {
    const el = await mount({ labels: { 'scion.dev/workspace-mode': 'per-agent' } });
    expect(text(el)).toBe('Empty directory per agent');
  });

  it('shows "Hub-managed workspace" for a shared workspace directory project', async () => {
    expect(text(await mount({}))).toBe('Hub-managed workspace');
    expect(text(await mount({ labels: { 'scion.dev/workspace-mode': 'shared' } }))).toBe(
      'Hub-managed workspace'
    );
  });

  it('shows "Linked project" for a linked project', async () => {
    const el = await mount({ projectType: 'linked' });
    expect(text(el)).toBe('Linked project');
  });

  it('keeps the clone-per-agent decorator for a git per-agent project', async () => {
    const el = await mount({
      gitRemote: 'https://github.com/acme/widgets.git',
      labels: { 'scion.dev/workspace-mode': 'per-agent' },
    });
    expect(text(el)).not.toContain('Empty directory per agent');
    expect(el.shadowRoot?.querySelector('sl-tooltip')?.getAttribute('content')).toBe(
      'Clone per agent'
    );
  });

  it.each([
    [undefined, 'Clone per agent'],
    [{ 'scion.dev/workspace-mode': 'shared' }, 'Shared workspace'],
    [{ 'scion.dev/workspace-mode': 'something-new' }, 'Clone per agent'],
    [{ 'scion.dev/workspace-mode': 'empty-per-agent' }, 'Clone per agent'],
    [{ 'scion.dev/workspace-mode': 'clone-per-agent' }, 'Clone per agent'],
    [{ 'scion.dev/workspace-mode': 'worktree-per-agent' }, 'Worktree per agent'],
  ] as [Record<string, string> | undefined, string][])(
    'shows the hub-resolved decorator for a git project labelled %j',
    async (labels, tooltip) => {
      const el = await mount({ gitRemote: 'https://github.com/acme/widgets.git', labels });
      expect(el.shadowRoot?.querySelector('sl-tooltip')?.getAttribute('content')).toBe(tooltip);
    }
  );
});

describe('scion-git-remote-display multi-provider links', () => {
  it('links only GitHub when scm.multi_provider is off', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, false);
    const gh = await mount({ gitRemote: 'git@github.com:acme/api.git' });
    const ghLink = gh.shadowRoot?.querySelector('a');
    expect(ghLink?.getAttribute('href')).toBe('https://github.com/acme/api');
    expect(ghLink?.textContent).toBe('github.com/acme/api');

    const gl = await mount({ gitRemote: 'https://gitlab.com/grp/sub/api.git' });
    expect(gl.shadowRoot?.querySelector('a')).toBeNull();
    expect(text(gl)).toContain('https://gitlab.com/grp/sub/api.git');
  });

  it('preserves exact baseline gitHubLink behavior when scm.multi_provider is off', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, false);

    // ssh:// and ssh.github.com were not linked before P8
    const sshProto = await mount({ gitRemote: 'ssh://git@github.com/acme/api.git' });
    expect(sshProto.shadowRoot?.querySelector('a')).toBeNull();

    const sshAlt = await mount({ gitRemote: 'git@ssh.github.com:acme/api.git' });
    expect(sshAlt.shadowRoot?.querySelector('a')).toBeNull();

    // Extra path segments on github.com HTTPS URLs remained linked before P8
    const extra = await mount({ gitRemote: 'https://github.com/acme/api/extra' });
    const extraAnchor = extra.shadowRoot?.querySelector('a');
    expect(extraAnchor?.getAttribute('href')).toBe('https://github.com/acme/api/extra');
    expect(extraAnchor?.textContent).toBe('github.com/acme/api/extra');
  });

  it.each([
    ['https://github.com/acme/api.git', 'https://github.com/acme/api', 'github.com/acme/api'],
    ['git@github.com:acme/api.git', 'https://github.com/acme/api', 'github.com/acme/api'],
    [
      'https://gitlab.com/grp/sub/api.git',
      'https://gitlab.com/grp/sub/api',
      'gitlab.com/grp/sub/api',
    ],
    ['git@gitlab.com:grp/sub/api.git', 'https://gitlab.com/grp/sub/api', 'gitlab.com/grp/sub/api'],
    [
      'https://dev.azure.com/acme/proj/_git/api',
      'https://dev.azure.com/acme/proj/_git/api',
      'dev.azure.com/acme/proj/_git/api',
    ],
    [
      'git@ssh.dev.azure.com:v3/acme/proj/api',
      'https://dev.azure.com/acme/proj/_git/api',
      'dev.azure.com/acme/proj/_git/api',
    ],
    [
      'https://acme.visualstudio.com/proj/_git/api',
      'https://dev.azure.com/acme/proj/_git/api',
      'dev.azure.com/acme/proj/_git/api',
    ],
    ['https://bitbucket.org/ws/api.git', 'https://bitbucket.org/ws/api', 'bitbucket.org/ws/api'],
    ['git@bitbucket.org:ws/api.git', 'https://bitbucket.org/ws/api', 'bitbucket.org/ws/api'],
  ])('links %s to %s when scm.multi_provider is on', async (remote, wantHref, wantDisplay) => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    const el = await mount({ gitRemote: remote });
    const anchor = el.shadowRoot?.querySelector('a');
    expect(anchor?.getAttribute('href')).toBe(wantHref);
    expect(anchor?.textContent).toBe(wantDisplay);
  });

  it('keeps the GitHub App badge GitHub-only', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    const gh = await mount({
      gitRemote: 'https://github.com/acme/api.git',
      githubInstallationId: 12345,
    });
    expect(gh.shadowRoot?.querySelector('sl-icon[name="github"]')).not.toBeNull();

    const gl = await mount({
      gitRemote: 'https://gitlab.com/grp/api.git',
      githubInstallationId: 12345,
    });
    expect(gl.shadowRoot?.querySelector('sl-icon[name="github"]')).toBeNull();
  });
});
