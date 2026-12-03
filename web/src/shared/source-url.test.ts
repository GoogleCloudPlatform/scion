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

import { afterEach, describe, it, expect } from 'vitest';
import {
  SCM_MULTI_PROVIDER_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../utils/feature-flags.js';
import { commitTreeUrl, describeSourceUrl, isTemplateSourceRefreshable } from './source-url.js';

afterEach(() => {
  delete window.__SCION_FEATURES__;
  resetServerFlagStateForTests();
});

describe('isTemplateSourceRefreshable', () => {
  it.each([
    ['https://github.com/acme/repo/tree/main/.scion/templates/t', true],
    ['https://GitHub.com/acme/repo', true],
    ['', false],
    [undefined, false],
    ['builtin://scion/1.0/template/default', false],
    ['http://github.com/acme/repo', false],
    ['https://example.com/t.tgz', false],
    ['https://other.github.com/acme/repo', false],
    ['https://user:secret@github.com/acme/repo', false],
    [':gcs:bucket/path', false],
    ['not a url', false],
    // Non-GitHub providers are not refreshable while scm.multi_provider is off.
    ['https://gitlab.com/grp/repo/-/tree/main/.scion/templates/t', false],
    ['https://dev.azure.com/acme/proj/_git/repo?path=/templates', false],
    ['https://acme.visualstudio.com/proj/_git/repo', false],
    ['https://bitbucket.org/ws/repo/src/main/templates', false],
  ])('flag off: %s -> %s', (url, want) => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, false);
    expect(isTemplateSourceRefreshable(url)).toBe(want);
  });

  it.each([
    ['https://github.com/acme/repo/tree/main/.scion/templates/t', true],
    ['https://gitlab.com/grp/sub/repo/-/tree/main/.scion/templates/t', true],
    ['https://dev.azure.com/acme/proj/_git/repo?path=/templates', true],
    ['https://acme.visualstudio.com/proj/_git/repo', true],
    ['https://bitbucket.org/ws/repo/src/main/templates', true],
    // Non-web hosts, HTTP, credentials, and unknown hosts stay rejected.
    ['https://vs-ssh.visualstudio.com/v3/acme/proj/repo', false],
    ['https://ssh.dev.azure.com/v3/acme/proj/repo', false],
    ['http://gitlab.com/grp/repo', false],
    ['https://user:secret@gitlab.com/grp/repo', false],
    ['https://example.com/t.tgz', false],
  ])('flag on: %s -> %s', (url, want) => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    expect(isTemplateSourceRefreshable(url)).toBe(want);
  });
});

describe('describeSourceUrl', () => {
  it('links http(s) sources without credentials or the git+ prefix', () => {
    expect(describeSourceUrl('git+https://user:secret@github.com/acme/repo')).toEqual({
      text: 'https://github.com/acme/repo',
      href: 'https://github.com/acme/repo',
    });
  });

  it('shows built-in sources as text', () => {
    expect(describeSourceUrl('builtin://scion/1.0/template/default')).toEqual({
      text: 'builtin://scion/1.0/template/default',
      href: null,
    });
  });

  it('returns null for an empty source', () => {
    expect(describeSourceUrl('')).toBeNull();
    expect(describeSourceUrl(undefined)).toBeNull();
  });

  // The display never shows credentials embedded in a source string.
  it.each([
    ':s3,access_key_id=AKIA,secret_access_key=secret:bucket/path',
    ':gcs,service_account_credentials=secret:bucket',
    's3://key:secret@bucket/path',
    'builtin://user:secret@scion/1.0/template/default',
    'mailto:secret@example.com',
    'javascript:alert("secret")',
    'not a url secret',
    'https://github.com/acme/repo?token=secret',
    'https://github.com/acme/repo#secret',
  ])('never shows credentials embedded in %s', (raw) => {
    const shown = describeSourceUrl(raw);
    expect(shown).not.toBeNull();
    expect(shown!.text).not.toContain('secret');
    expect(shown!.href ?? '').not.toContain('secret');
    if (shown!.href) expect(shown!.href).toMatch(/^https?:/);
  });
});

describe('commitTreeUrl', () => {
  const sha = '0123456789abcdef0123456789abcdef01234567';

  it.each([
    [
      'https://github.com/acme/repo/tree/main/.scion/templates/my-tpl',
      sha,
      `https://github.com/acme/repo/tree/${sha}/.scion/templates/my-tpl`,
    ],
    ['https://github.com/acme/repo/tree/dev', sha, `https://github.com/acme/repo/tree/${sha}`],
    ['https://github.com/acme/repo', sha, `https://github.com/acme/repo/tree/${sha}`],
    ['https://github.com/acme/repo.git', sha, `https://github.com/acme/repo/tree/${sha}`],
    [
      'git+https://github.com/acme/repo/tree/main/templates/a',
      sha,
      `https://github.com/acme/repo/tree/${sha}/templates/a`,
    ],
    ['https://example.com/acme/repo/tree/main/t', sha, null],
    ['builtin://scion/1.0/template/default', sha, null],
    ['https://github.com/acme/repo/tree/main/t', 'abc1234', null],
    ['https://github.com/acme/repo/tree/main/t', '', null],
    [undefined, sha, null],
    // Non-GitHub URLs return null while scm.multi_provider is off.
    ['https://gitlab.com/grp/sub/repo/-/tree/main/templates/a', sha, null],
    ['https://dev.azure.com/acme/proj/_git/repo?path=/templates/a', sha, null],
    ['https://bitbucket.org/ws/repo/src/main/templates/a', sha, null],
  ])('flag off: %s @ %s -> %s', (url, commit, want) => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, false);
    expect(commitTreeUrl(url, commit)).toBe(want);
  });

  it.each([
    [
      'https://github.com/acme/repo/tree/main/templates/a',
      sha,
      `https://github.com/acme/repo/tree/${sha}/templates/a`,
    ],
    [
      'https://gitlab.com/grp/sub/repo/-/tree/main/templates/a',
      sha,
      `https://gitlab.com/grp/sub/repo/-/tree/${sha}/templates/a`,
    ],
    ['https://gitlab.com/grp/repo.git', sha, `https://gitlab.com/grp/repo/-/tree/${sha}`],
    ['https://gitlab.com/grp/repo/-/blob/main/README.md', sha, null],
    [
      'https://dev.azure.com/acme/proj/_git/repo?path=/templates/a&version=GBmain',
      sha,
      `https://dev.azure.com/acme/proj/_git/repo?version=GC${sha}&path=%2Ftemplates%2Fa`,
    ],
    [
      'https://acme.visualstudio.com/proj/_git/repo',
      sha,
      `https://dev.azure.com/acme/proj/_git/repo?version=GC${sha}`,
    ],
    [
      'https://bitbucket.org/ws/repo/src/main/templates/a',
      sha,
      `https://bitbucket.org/ws/repo/src/${sha}/templates/a`,
    ],
    ['https://bitbucket.org/ws/repo.git', sha, `https://bitbucket.org/ws/repo/src/${sha}`],
    ['https://bitbucket.org/ws/repo.GIT', sha, `https://bitbucket.org/ws/repo/src/${sha}`],
    ['https://gitlab.com/grp/repo.GIT', sha, `https://gitlab.com/grp/repo/-/tree/${sha}`],
    ['https://github.com/acme/repo.GIT', sha, `https://github.com/acme/repo/tree/${sha}`],
    ['https://bitbucket.org/ws/repo/downloads/file.tgz', sha, null],
  ])('flag on: %s @ %s -> %s', (url, commit, want) => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    expect(commitTreeUrl(url, commit)).toBe(want);
  });
});
