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

/**
 * Helpers for resource source URLs (the URL a template or harness config was
 * imported from).
 */

import { scmMultiProviderEnabled } from '../utils/feature-flags.js';
import { lookupScmWebHost, parseScmRemote, scmCommitTreeUrl, type ParsedScmRepo } from './scm.js';

/**
 * Whether a template's stored source URL is one the hub can refresh from: an
 * https URL on a supported SaaS SCM web host (GitHub only when
 * `scm.multi_provider` is off; GitHub, GitLab, Azure DevOps, and Bitbucket
 * when on). Built-in (builtin://) and empty sources are not. The hub applies
 * the full check; this only decides whether to offer the action.
 */
export function isTemplateSourceRefreshable(sourceUrl: string | undefined | null): boolean {
  if (!sourceUrl) return false;
  try {
    const u = new URL(sourceUrl.trim());
    if (u.protocol !== 'https:' || u.username !== '' || u.password !== '') {
      return false;
    }
    const entry = lookupScmWebHost(u.hostname);
    if (!entry) return false;
    if (!scmMultiProviderEnabled() && entry.provider !== 'github') {
      return false;
    }
    return true;
  } catch {
    return false;
  }
}

/** How a stored source is shown: its text, and a link target when it is a web URL. */
export interface SourceDisplay {
  text: string;
  href: string | null;
}

/** Label shown for sources that are not web or built-in URLs. */
export const NON_WEB_SOURCE_LABEL = 'non-web source';

/**
 * Describes a stored source for display. The display never shows credentials
 * embedded in a source string: http(s) URLs are shown and linked without any
 * username, password, query or fragment (and without a git+ prefix), builtin:// URLs are shown
 * as text without any username or password, and every other source is shown
 * as a fixed label rather than its raw text. Query strings and fragments are
 * never shown. Returns null for an empty source.
 */
export function describeSourceUrl(sourceUrl: string | undefined | null): SourceDisplay | null {
  const raw = sourceUrl?.trim();
  if (!raw) return null;
  let u: URL;
  try {
    u = new URL(raw.replace(/^git\+/, ''));
  } catch {
    return { text: NON_WEB_SOURCE_LABEL, href: null };
  }
  if (!u.host) return { text: NON_WEB_SOURCE_LABEL, href: null };
  u.username = '';
  u.password = '';
  u.search = '';
  u.hash = '';
  if (u.protocol === 'https:' || u.protocol === 'http:') {
    return { text: u.toString(), href: u.toString() };
  }
  if (u.protocol === 'builtin:') {
    return { text: u.toString(), href: null };
  }
  return { text: NON_WEB_SOURCE_LABEL, href: null };
}

const COMMIT_SHA_RE = /^[0-9a-f]{40}$/;

function extractRepoAndSubPath(
  u: URL,
  provider: 'github' | 'gitlab' | 'azuredevops' | 'bitbucket'
): { repo: ParsedScmRepo; subPath: string } | null {
  const parts = u.pathname.split('/').filter(Boolean);

  switch (provider) {
    case 'github': {
      if (parts.length < 2) return null;
      const owner = parts[0];
      const repoName = parts[1].replace(/\.git$/, '');
      if (!owner || !repoName) return null;

      let subPath = '';
      const rest = parts.slice(2);
      if (rest.length > 0) {
        if (rest[0] === 'tree') {
          if (rest.length < 2) return null;
          subPath = rest.slice(2).join('/');
        } else if (rest[0] === 'archive' || rest[0] === 'blob' || rest[0] === 'releases') {
          return null;
        } else {
          subPath = rest.join('/');
        }
      }
      return {
        repo: {
          provider: 'github',
          host: 'github.com',
          path: [owner, repoName],
          canonical: `github.com/${owner.toLowerCase()}/${repoName.toLowerCase()}`,
        },
        subPath,
      };
    }

    case 'gitlab': {
      const dashIdx = parts.indexOf('-');
      let repoParts: string[];
      let subPath = '';
      if (dashIdx >= 0) {
        repoParts = parts.slice(0, dashIdx);
        const afterDash = parts.slice(dashIdx + 1);
        if (afterDash[0] === 'tree') {
          if (afterDash.length < 2) return null;
          subPath = afterDash.slice(2).join('/');
        } else {
          return null;
        }
      } else {
        repoParts = parts;
      }
      if (repoParts.length < 2) return null;
      const cleaned = [...repoParts];
      cleaned[cleaned.length - 1] = cleaned[cleaned.length - 1].replace(/\.git$/, '');
      if (cleaned.some((seg) => !seg)) return null;
      return {
        repo: {
          provider: 'gitlab',
          host: 'gitlab.com',
          path: cleaned,
          canonical: `gitlab.com/${cleaned.join('/').toLowerCase()}`,
        },
        subPath,
      };
    }

    case 'azuredevops': {
      const parsed = parseScmRemote(`${u.origin}${u.pathname}`);
      if (!parsed.ok || parsed.repo.provider !== 'azuredevops') return null;
      const rawPath = u.searchParams.get('path') ?? '';
      const subPath = rawPath.replace(/^\/+|\/+$/g, '');
      return { repo: parsed.repo, subPath };
    }

    case 'bitbucket': {
      if (parts.length < 2) return null;
      const ws = parts[0];
      const repoName = parts[1].replace(/\.git$/, '');
      if (!ws || !repoName) return null;

      let subPath = '';
      const rest = parts.slice(2);
      if (rest.length > 0) {
        if (rest[0] === 'src') {
          if (rest.length < 2) return null;
          subPath = rest.slice(2).join('/');
        } else if (rest[0] === 'downloads' || rest[0] === 'get' || rest[0] === 'raw') {
          return null;
        } else {
          subPath = rest.join('/');
        }
      }
      return {
        repo: {
          provider: 'bitbucket',
          host: 'bitbucket.org',
          path: [ws, repoName],
          canonical: `bitbucket.org/${ws.toLowerCase()}/${repoName.toLowerCase()}`,
        },
        subPath,
      };
    }
  }
}

/**
 * Builds a provider-native tree link pinned to a specific commit SHA for a
 * template's SCM source URL (GitHub only when `scm.multi_provider` is off;
 * GitHub, GitLab, Azure DevOps, and Bitbucket when on).
 * Returns null if sourceUrl is not a supported folder/repo URL or commit is
 * not a 40-char lowercase hex SHA.
 */
export function commitTreeUrl(
  sourceUrl: string | undefined | null,
  commit: string | undefined | null
): string | null {
  if (!sourceUrl || !commit || !COMMIT_SHA_RE.test(commit)) return null;
  let u: URL;
  try {
    u = new URL(sourceUrl.trim().replace(/^git\+/, ''));
  } catch {
    return null;
  }
  if (u.protocol !== 'https:' || u.username !== '' || u.password !== '') {
    return null;
  }
  const entry = lookupScmWebHost(u.hostname);
  if (!entry) return null;
  if (!scmMultiProviderEnabled() && entry.provider !== 'github') {
    return null;
  }

  const extracted = extractRepoAndSubPath(u, entry.provider);
  if (!extracted) return null;
  return scmCommitTreeUrl(extracted.repo, commit, extracted.subPath);
}
