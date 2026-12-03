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

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, expect, it } from 'vitest';

import {
  SCM_PROVIDERS,
  detectScmProvider,
  getScmProviderEntry,
  lookupScmHost,
  lookupScmWebHost,
  matchProviderSecretKeys,
  parseScmRemote,
  scmCommitTreeUrl,
  scmProviderIcon,
  scmRepoDisplayPath,
  scmRepoWebUrl,
} from './scm.js';

interface FixtureProvider {
  provider: string;
  displayName: string;
  webHost: string;
  webHostAliases: string[];
  gitHosts: string[];
  defaultTokenEnv: string;
  tokenKeyPrefix: string;
}

interface FixtureHostLookupCase {
  host: string;
  lookupProvider: string;
  webHostProvider: string;
}

interface FixtureParseCase {
  input: string;
  provider: string;
  host: string;
  path: string[];
  canonical: string;
  error: string;
}

interface ScmFixture {
  providers: FixtureProvider[];
  hostLookupCases: FixtureHostLookupCase[];
  parseRemoteCases: FixtureParseCase[];
}

const __dirname = dirname(fileURLToPath(import.meta.url));
const FIXTURE_PATH = resolve(__dirname, '../../../pkg/scm/testdata/saas_providers_fixture.json');
const fixture: ScmFixture = JSON.parse(readFileSync(FIXTURE_PATH, 'utf-8')) as ScmFixture;

describe('scm.ts parity with pkg/scm fixture', () => {
  it('matches the built-in SaaS provider table from pkg/scm', () => {
    const actual: FixtureProvider[] = SCM_PROVIDERS.map((p) => ({
      provider: p.provider,
      displayName: p.displayName,
      webHost: p.webHost,
      webHostAliases: [...p.webHostAliases],
      gitHosts: [...p.gitHosts],
      defaultTokenEnv: p.defaultTokenEnv,
      tokenKeyPrefix: p.tokenKeyPrefix,
    }));
    expect(actual).toEqual(fixture.providers);
  });

  it('matches HostTable.Lookup and HostTable.LookupWebHost for every fixture host', () => {
    for (const tc of fixture.hostLookupCases) {
      expect(lookupScmHost(tc.host)?.provider ?? '', `Lookup(${tc.host})`).toBe(tc.lookupProvider);
      expect(lookupScmWebHost(tc.host)?.provider ?? '', `LookupWebHost(${tc.host})`).toBe(
        tc.webHostProvider
      );
    }
  });

  it('matches pkg/scm.ParseRemote for every fixture remote', () => {
    for (const tc of fixture.parseRemoteCases) {
      const got = parseScmRemote(tc.input);
      if (tc.error === '') {
        expect(got.ok, `ParseRemote(${tc.input}) ok`).toBe(true);
        if (got.ok) {
          expect(got.repo.provider, `provider(${tc.input})`).toBe(tc.provider);
          expect(got.repo.host, `host(${tc.input})`).toBe(tc.host);
          expect([...got.repo.path], `path(${tc.input})`).toEqual(tc.path);
          expect(got.repo.canonical, `canonical(${tc.input})`).toBe(tc.canonical);
        }
      } else if (tc.error === 'unknown_provider') {
        expect(got.ok, `ParseRemote(${tc.input}) ok`).toBe(false);
        if (!got.ok && got.error === 'unknown_provider') {
          expect(got.repo.provider).toBe('');
          expect(got.repo.host, `host(${tc.input})`).toBe(tc.host);
          expect([...got.repo.path], `path(${tc.input})`).toEqual(tc.path);
          expect(got.repo.canonical, `canonical(${tc.input})`).toBe(tc.canonical);
        } else {
          expect.fail(`Expected unknown_provider for ${tc.input}, got ${JSON.stringify(got)}`);
        }
      } else {
        expect(got, `ParseRemote(${tc.input})`).toEqual({ ok: false, error: 'invalid_remote' });
      }
    }
  });
});

describe('scm.ts helpers', () => {
  const sha = 'a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2';

  it('detects provider from URLs and bare host/path strings', () => {
    expect(detectScmProvider('https://github.com/org/repo')?.provider).toBe('github');
    expect(detectScmProvider('git@gitlab.com:grp/sub/repo.git')?.provider).toBe('gitlab');
    expect(detectScmProvider('https://dev.azure.com/org/proj/_git/repo')?.provider).toBe(
      'azuredevops'
    );
    expect(detectScmProvider('https://acme.visualstudio.com/proj/_git/repo')?.provider).toBe(
      'azuredevops'
    );
    expect(detectScmProvider('git@bitbucket.org:ws/repo.git')?.provider).toBe('bitbucket');
    expect(detectScmProvider('gitlab.com/grp/repo')?.provider).toBe('gitlab');
    expect(detectScmProvider('https://git.example.com/org/repo')).toBeNull();
    expect(detectScmProvider('')).toBeNull();
  });

  it('returns distinct provider icons and falls back to git', () => {
    expect(scmProviderIcon('github')).toBe('github');
    expect(scmProviderIcon('gitlab')).toBe('gitlab');
    expect(scmProviderIcon('azuredevops')).toBe('microsoft');
    expect(scmProviderIcon('bitbucket')).toBe('bucket');
    expect(scmProviderIcon('')).toBe('git');
    expect(scmProviderIcon(null)).toBe('git');
    expect(scmProviderIcon(undefined)).toBe('git');
  });

  it('builds web URLs and display paths for all four providers', () => {
    const cases = [
      {
        remote: 'git@github.com:acme/api.git',
        url: 'https://github.com/acme/api',
        display: 'github.com/acme/api',
      },
      {
        remote: 'git@gitlab.com:grp/sub/api.git',
        url: 'https://gitlab.com/grp/sub/api',
        display: 'gitlab.com/grp/sub/api',
      },
      {
        remote: 'git@ssh.dev.azure.com:v3/acme/proj/api',
        url: 'https://dev.azure.com/acme/proj/_git/api',
        display: 'dev.azure.com/acme/proj/_git/api',
      },
      {
        remote: 'git@bitbucket.org:ws/api.git',
        url: 'https://bitbucket.org/ws/api',
        display: 'bitbucket.org/ws/api',
      },
    ];
    for (const tc of cases) {
      const parsed = parseScmRemote(tc.remote);
      expect(parsed.ok).toBe(true);
      if (parsed.ok) {
        expect(scmRepoWebUrl(parsed.repo)).toBe(tc.url);
        expect(scmRepoDisplayPath(parsed.repo)).toBe(tc.display);
      }
    }
  });

  it('builds commit tree URLs per provider', () => {
    const gh = parseScmRemote('https://github.com/acme/api');
    const gl = parseScmRemote('https://gitlab.com/grp/sub/api');
    const ado = parseScmRemote('https://dev.azure.com/acme/proj/_git/api');
    const bb = parseScmRemote('https://bitbucket.org/ws/api');
    if (!gh.ok || !gl.ok || !ado.ok || !bb.ok) throw new Error('unexpected parse failure');

    expect(scmCommitTreeUrl(gh.repo, sha)).toBe(`https://github.com/acme/api/tree/${sha}`);
    expect(scmCommitTreeUrl(gh.repo, sha, 'templates/go')).toBe(
      `https://github.com/acme/api/tree/${sha}/templates/go`
    );

    expect(scmCommitTreeUrl(gl.repo, sha)).toBe(`https://gitlab.com/grp/sub/api/-/tree/${sha}`);
    expect(scmCommitTreeUrl(gl.repo, sha, 'templates/go')).toBe(
      `https://gitlab.com/grp/sub/api/-/tree/${sha}/templates/go`
    );

    expect(scmCommitTreeUrl(ado.repo, sha)).toBe(
      `https://dev.azure.com/acme/proj/_git/api?version=GC${sha}`
    );
    expect(scmCommitTreeUrl(ado.repo, sha, 'templates/go')).toBe(
      `https://dev.azure.com/acme/proj/_git/api?version=GC${sha}&path=%2Ftemplates%2Fgo`
    );

    expect(scmCommitTreeUrl(bb.repo, sha)).toBe(`https://bitbucket.org/ws/api/src/${sha}`);
    expect(scmCommitTreeUrl(bb.repo, sha, 'templates/go')).toBe(
      `https://bitbucket.org/ws/api/src/${sha}/templates/go`
    );

    // Rejects invalid SHAs
    expect(scmCommitTreeUrl(gh.repo, 'not-a-sha')).toBeNull();
    expect(scmCommitTreeUrl(gh.repo, sha.toUpperCase())).toBeNull();
    expect(scmCommitTreeUrl(gh.repo, null)).toBeNull();
  });

  it('matches default and convention secret keys per provider without cross-provider bleed', () => {
    const keys = [
      'GITHUB_TOKEN',
      'GH_ACME__REPO',
      'GH_ACME',
      'GH_',
      'GL_GRP__SUB__API',
      'AZURE_DEVOPS_EXT_PAT',
      'ADO_ORG__PROJ',
      'BB_WS__REPO',
      'UNRELATED_SECRET',
    ];

    const gh = matchProviderSecretKeys(getScmProviderEntry('github'), keys);
    expect(gh.hasDefault).toBe(true);
    expect(gh.conventionKeys).toEqual(['GH_ACME', 'GH_ACME__REPO']);

    const gl = matchProviderSecretKeys(getScmProviderEntry('gitlab'), keys);
    expect(gl.hasDefault).toBe(false);
    expect(gl.conventionKeys).toEqual(['GL_GRP__SUB__API']);

    const ado = matchProviderSecretKeys(getScmProviderEntry('azuredevops'), keys);
    expect(ado.hasDefault).toBe(true);
    expect(ado.conventionKeys).toEqual(['ADO_ORG__PROJ']);

    const bb = matchProviderSecretKeys(getScmProviderEntry('bitbucket'), keys);
    expect(bb.hasDefault).toBe(false);
    expect(bb.conventionKeys).toEqual(['BB_WS__REPO']);
  });
});
