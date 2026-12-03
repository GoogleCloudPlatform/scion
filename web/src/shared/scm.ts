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
 * Shared SCM provider table and URL parsers.
 *
 * Mirrors the built-in SaaS host table and remote parser in `pkg/scm`.
 * Pinned by `web/src/shared/scm.test.ts` against
 * `pkg/scm/testdata/saas_providers_fixture.json` so backend and frontend
 * cannot drift silently.
 */

export type ScmProvider = 'github' | 'gitlab' | 'azuredevops' | 'bitbucket';

export interface ScmProviderEntry {
  readonly provider: ScmProvider;
  readonly displayName: string;
  readonly webHost: string;
  readonly webHostAliases: readonly string[];
  readonly gitHosts: readonly string[];
  readonly defaultTokenEnv: string;
  /** Convention secret prefix (e.g. `GH_`, `GL_`, `ADO_`, `BB_`), mirrors `pkg/scmauth.Prefix`. */
  readonly tokenKeyPrefix: string;
  /** Shoelace / Bootstrap Icons `<sl-icon name="...">` for this provider. */
  readonly icon: string;
}

export interface ParsedScmRepo {
  readonly provider: ScmProvider | '';
  readonly host: string;
  readonly path: readonly string[];
  readonly canonical: string;
}

export type ParseScmRemoteResult =
  | { readonly ok: true; readonly repo: ParsedScmRepo }
  | { readonly ok: false; readonly error: 'unknown_provider'; readonly repo: ParsedScmRepo }
  | { readonly ok: false; readonly error: 'invalid_remote' };

/** Built-in SaaS SCM providers in canonical order (matches `pkg/scm.DefaultHostTable()`). */
export const SCM_PROVIDERS: readonly ScmProviderEntry[] = [
  {
    provider: 'github',
    displayName: 'GitHub',
    webHost: 'github.com',
    webHostAliases: [],
    gitHosts: ['github.com', 'ssh.github.com'],
    defaultTokenEnv: 'GITHUB_TOKEN',
    tokenKeyPrefix: 'GH_',
    icon: 'github',
  },
  {
    provider: 'gitlab',
    displayName: 'GitLab',
    webHost: 'gitlab.com',
    webHostAliases: [],
    gitHosts: ['gitlab.com', 'altssh.gitlab.com'],
    defaultTokenEnv: 'GITLAB_TOKEN',
    tokenKeyPrefix: 'GL_',
    icon: 'gitlab',
  },
  {
    provider: 'azuredevops',
    displayName: 'Azure DevOps',
    webHost: 'dev.azure.com',
    webHostAliases: ['*.visualstudio.com'],
    gitHosts: [
      'dev.azure.com',
      'ssh.dev.azure.com',
      '*.visualstudio.com',
      'vs-ssh.visualstudio.com',
    ],
    defaultTokenEnv: 'AZURE_DEVOPS_EXT_PAT',
    tokenKeyPrefix: 'ADO_',
    icon: 'microsoft',
  },
  {
    provider: 'bitbucket',
    displayName: 'Bitbucket',
    webHost: 'bitbucket.org',
    webHostAliases: [],
    gitHosts: ['bitbucket.org', 'altssh.bitbucket.org'],
    defaultTokenEnv: 'BITBUCKET_TOKEN',
    tokenKeyPrefix: 'BB_',
    icon: 'bucket',
  },
];

interface WildcardHost {
  readonly suffix: string;
  readonly entry: ScmProviderEntry;
}

const EXACT_HOSTS = new Map<string, ScmProviderEntry>();
const WEB_EXACT_HOSTS = new Map<string, ScmProviderEntry>();
const WILDCARD_HOSTS: WildcardHost[] = [];
const WEB_WILDCARD_HOSTS: WildcardHost[] = [];
const BY_PROVIDER = new Map<ScmProvider, ScmProviderEntry>();

function registerHost(pattern: string, entry: ScmProviderEntry, isWeb: boolean): void {
  const lower = pattern.toLowerCase().trim();
  if (!lower) return;
  if (lower.startsWith('*.') && lower.length > 2) {
    const suffix = lower.slice(1);
    if (!WILDCARD_HOSTS.some((w) => w.suffix === suffix)) {
      WILDCARD_HOSTS.push({ suffix, entry });
    }
    if (isWeb && !WEB_WILDCARD_HOSTS.some((w) => w.suffix === suffix)) {
      WEB_WILDCARD_HOSTS.push({ suffix, entry });
    }
    return;
  }
  if (!EXACT_HOSTS.has(lower)) {
    EXACT_HOSTS.set(lower, entry);
  }
  if (isWeb && !WEB_EXACT_HOSTS.has(lower)) {
    WEB_EXACT_HOSTS.set(lower, entry);
  }
}

for (const entry of SCM_PROVIDERS) {
  BY_PROVIDER.set(entry.provider, entry);
  registerHost(entry.webHost, entry, true);
  for (const h of entry.webHostAliases) {
    registerHost(h, entry, true);
  }
  for (const h of entry.gitHosts) {
    registerHost(h, entry, false);
  }
}

function matchSingleLabelWildcard(host: string, suffix: string): boolean {
  if (!host.endsWith(suffix) || host.length <= suffix.length) return false;
  const label = host.slice(0, host.length - suffix.length);
  if (!label || /[./:@ \t\r\n]/.test(label)) return false;
  return true;
}

/** Returns the provider entry for a known ScmProvider identifier. */
export function getScmProviderEntry(provider: ScmProvider): ScmProviderEntry {
  const entry = BY_PROVIDER.get(provider);
  if (!entry) {
    throw new Error(`Unknown SCM provider: ${provider}`);
  }
  return entry;
}

/**
 * Resolves any known web or git hostname to its ScmProviderEntry.
 * Mirrors `pkg/scm.HostTable.Lookup`.
 */
export function lookupScmHost(host: string | undefined | null): ScmProviderEntry | null {
  const h = host?.trim().toLowerCase() ?? '';
  if (!h) return null;
  const exact = EXACT_HOSTS.get(h);
  if (exact) return exact;
  for (const w of WILDCARD_HOSTS) {
    if (matchSingleLabelWildcard(h, w.suffix)) return w.entry;
  }
  return null;
}

/**
 * Resolves a web hostname (webHost or webHostAliases) to its ScmProviderEntry.
 * Does not let a wildcard alias (e.g. `*.visualstudio.com`) match an exact
 * non-web host (e.g. `vs-ssh.visualstudio.com`).
 * Mirrors `pkg/scm.HostTable.LookupWebHost`.
 */
export function lookupScmWebHost(host: string | undefined | null): ScmProviderEntry | null {
  const h = host?.trim().toLowerCase() ?? '';
  if (!h) return null;
  const exact = WEB_EXACT_HOSTS.get(h);
  if (exact) return exact;
  if (EXACT_HOSTS.has(h)) return null;
  for (const w of WEB_WILDCARD_HOSTS) {
    if (matchSingleLabelWildcard(h, w.suffix)) return w.entry;
  }
  return null;
}

/** Returns the `<sl-icon name="...">` for a provider, or `'git'` when unknown. */
export function scmProviderIcon(provider: ScmProvider | '' | null | undefined): string {
  if (!provider) return 'git';
  return BY_PROVIDER.get(provider)?.icon ?? 'git';
}

/**
 * Best-effort provider detection from any remote URL, web URL, or bare
 * `host/path` string. Used for UI hints and icons.
 */
export function detectScmProvider(raw: string | undefined | null): ScmProviderEntry | null {
  const s = raw?.trim() ?? '';
  if (!s) return null;
  const stripped = s.replace(/^git\+/, '');

  const split = splitRemoteHostAndPath(stripped);
  if (split) {
    return lookupScmHost(split.host);
  }

  // Fallback for bare host/path strings (e.g. "github.com/org/repo").
  const slashIdx = stripped.indexOf('/');
  if (slashIdx > 0 && !stripped.startsWith('/') && !stripped.startsWith('.')) {
    return lookupScmHost(stripped.slice(0, slashIdx));
  }
  return null;
}

function hasAsciiControlChar(s: string): boolean {
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return true;
  }
  return false;
}

function splitRemoteHostAndPath(s: string): { host: string; rawPath: string } | null {
  if (s.startsWith('/') || s.startsWith('./') || s.startsWith('../')) {
    return null;
  }

  const schemeIdx = s.indexOf('://');
  if (schemeIdx > 0) {
    const scheme = s.slice(0, schemeIdx).toLowerCase();
    if (scheme !== 'https' && scheme !== 'http' && scheme !== 'ssh' && scheme !== 'git') {
      return null;
    }
    // Go's net/url.Parse rejects ASCII control characters in URLs; WHATWG URL
    // silently strips \t, \r, \n.
    if (hasAsciiControlChar(s)) {
      return null;
    }
    let u: URL;
    try {
      u = new URL(s);
    } catch {
      return null;
    }
    let h = u.hostname;
    if (!h) return null;
    // Strip IPv6 brackets to match Go's url.URL.Hostname().
    if (h.startsWith('[') && h.endsWith(']')) {
      h = h.slice(1, -1);
    }
    // Extract the raw path directly from the input string rather than WHATWG
    // u.pathname (which stays percent-encoded and resolves dot-segments) and
    // percent-decode it to match Go's url.URL.Path.
    const afterScheme = s.slice(schemeIdx + 3);
    const queryOrFragIdx = afterScheme.search(/[?#]/);
    const withoutQuery = queryOrFragIdx >= 0 ? afterScheme.slice(0, queryOrFragIdx) : afterScheme;
    const pathStart = withoutQuery.indexOf('/');
    const authority = pathStart >= 0 ? withoutQuery.slice(0, pathStart) : withoutQuery;
    if (authority.includes('\\')) {
      return null;
    }
    const rawPathEncoded = pathStart >= 0 ? withoutQuery.slice(pathStart) : '';
    let decodedPath: string;
    try {
      decodedPath = decodeURIComponent(rawPathEncoded);
    } catch {
      return null;
    }
    return { host: h, rawPath: decodedPath };
  }

  // SCP-style SSH shorthand: [user@]host:path
  let afterUser = s;
  const atIdx = s.indexOf('@');
  if (atIdx >= 0) {
    const userPart = s.slice(0, atIdx);
    if (!userPart || userPart.includes('/') || userPart.includes(':')) {
      return null;
    }
    afterUser = s.slice(atIdx + 1);
    const secondAt = afterUser.indexOf('@');
    if (secondAt >= 0) {
      const slashIdx = afterUser.indexOf('/');
      if (slashIdx < 0 || secondAt < slashIdx) {
        return null;
      }
    }
  }

  if (afterUser.startsWith('[')) {
    const end = afterUser.indexOf(']');
    if (end < 0 || end + 1 >= afterUser.length || afterUser[end + 1] !== ':') {
      return null;
    }
    const ipLit = afterUser.slice(1, end);
    const p = afterUser.slice(end + 2);
    if (!ipLit || !p) return null;
    return { host: ipLit, rawPath: p };
  }

  const colonIdx = afterUser.indexOf(':');
  if (colonIdx <= 0) return null;
  const slashIdx = afterUser.indexOf('/');
  if (slashIdx >= 0 && slashIdx < colonIdx) return null;
  const h = afterUser.slice(0, colonIdx);
  const p = afterUser.slice(colonIdx + 1);
  if (!h || !p) return null;
  return { host: h, rawPath: p };
}

function splitCleanPath(rawPath: string): string[] | null {
  const trimmed = rawPath.replace(/^\/+|\/+$/g, '');
  if (!trimmed) return null;
  if (trimmed.includes('\\') || trimmed.includes('\x00')) return null;
  const parts = trimmed.split('/');
  for (const p of parts) {
    if (!p || p === '.' || p === '..') return null;
  }
  return parts;
}

function stripTrailingDotGit(segs: readonly string[]): string[] {
  if (segs.length === 0) return [];
  const out = [...segs];
  const last = out[out.length - 1];
  if (last.length > 4 && last.toLowerCase().endsWith('.git')) {
    out[out.length - 1] = last.slice(0, -4);
  }
  return out;
}

function canonicalizeRepo(host: string, path: readonly string[]): string {
  const h = host.trim().toLowerCase();
  if (!h) return '';
  if (path.length === 0) return h;
  return `${h}/${path.join('/').toLowerCase()}`;
}

function normalizeADOPath(host: string, segs: readonly string[]): string[] | null {
  if (host === 'ssh.dev.azure.com' || host === 'vs-ssh.visualstudio.com') {
    if (segs.length !== 4 || segs[0].toLowerCase() !== 'v3') return null;
    const out = stripTrailingDotGit(segs.slice(1));
    if (!out[0] || !out[1] || !out[2]) return null;
    return out;
  }

  if (host.endsWith('.visualstudio.com')) {
    const org = host.slice(0, host.length - '.visualstudio.com'.length);
    if (!org || org.includes('.')) return null;
    let rest = [...segs];
    if (rest.length >= 1 && rest[0].toLowerCase() === 'defaultcollection') {
      rest = rest.slice(1);
    }
    if (rest.length === 3 && rest[1] === '_git') {
      const repo = stripTrailingDotGit([rest[2]])[0];
      if (!rest[0] || !repo) return null;
      return [org, rest[0], repo];
    }
    if (rest.length === 2 && rest[0] === '_git') {
      const repo = stripTrailingDotGit([rest[1]])[0];
      if (!repo) return null;
      return [org, repo, repo];
    }
    return null;
  }

  if (segs.length === 4 && segs[2] === '_git') {
    const repo = stripTrailingDotGit([segs[3]])[0];
    if (!segs[0] || !segs[1] || !repo) return null;
    return [segs[0], segs[1], repo];
  }
  if (segs.length === 3 && segs[1] === '_git') {
    const repo = stripTrailingDotGit([segs[2]])[0];
    if (!segs[0] || !repo) return null;
    return [segs[0], repo, repo];
  }
  return null;
}

function normalizeProviderPath(
  provider: ScmProvider,
  host: string,
  segs: readonly string[]
): string[] | null {
  switch (provider) {
    case 'github':
    case 'bitbucket': {
      if (segs.length !== 2) return null;
      const out = stripTrailingDotGit(segs);
      if (!out[0] || !out[1]) return null;
      return out;
    }
    case 'gitlab': {
      const dashIdx = segs.indexOf('-');
      const trimmed = dashIdx >= 0 ? segs.slice(0, dashIdx) : segs;
      if (trimmed.length < 2) return null;
      const out = stripTrailingDotGit(trimmed);
      if (out.some((seg) => !seg)) return null;
      return out;
    }
    case 'azuredevops':
      return normalizeADOPath(host, segs);
  }
}

/**
 * Parses https, http, ssh://, git://, and scp-style git remotes into a
 * ParsedScmRepo. Exact mirror of `pkg/scm.ParseRemote`.
 */
export function parseScmRemote(raw: string): ParseScmRemoteResult {
  const s = raw.trim();
  if (!s) return { ok: false, error: 'invalid_remote' };

  const split = splitRemoteHostAndPath(s);
  if (!split) return { ok: false, error: 'invalid_remote' };

  const host = split.host.toLowerCase();
  const segs = splitCleanPath(split.rawPath);
  if (!segs) return { ok: false, error: 'invalid_remote' };

  const entry = lookupScmHost(host);
  if (!entry) {
    const cleaned = stripTrailingDotGit(segs);
    if (cleaned.length === 0) return { ok: false, error: 'invalid_remote' };
    return {
      ok: false,
      error: 'unknown_provider',
      repo: {
        provider: '',
        host,
        path: cleaned,
        canonical: canonicalizeRepo(host, cleaned),
      },
    };
  }

  const repoPath = normalizeProviderPath(entry.provider, host, segs);
  if (!repoPath) return { ok: false, error: 'invalid_remote' };

  const canonicalHost = entry.webHost || host;
  return {
    ok: true,
    repo: {
      provider: entry.provider,
      host: canonicalHost,
      path: repoPath,
      canonical: canonicalizeRepo(canonicalHost, repoPath),
    },
  };
}

/**
 * Builds the canonical HTTPS browser URL for a parsed SCM repository.
 */
export function scmRepoWebUrl(repo: ParsedScmRepo): string | null {
  switch (repo.provider) {
    case 'github':
    case 'bitbucket':
      if (repo.path.length !== 2) return null;
      return `https://${repo.host}/${repo.path[0]}/${repo.path[1]}`;
    case 'gitlab':
      if (repo.path.length < 2) return null;
      return `https://${repo.host}/${repo.path.join('/')}`;
    case 'azuredevops':
      if (repo.path.length !== 3) return null;
      return `https://${repo.host}/${repo.path[0]}/${repo.path[1]}/_git/${repo.path[2]}`;
    default:
      return null;
  }
}

/**
 * Builds the concise display string (without scheme) for a parsed SCM repository.
 */
export function scmRepoDisplayPath(repo: ParsedScmRepo): string {
  const webUrl = scmRepoWebUrl(repo);
  if (webUrl) return webUrl.replace(/^https:\/\//, '');
  return repo.canonical;
}

const COMMIT_SHA_RE = /^[0-9a-f]{40}$/;

/**
 * Result of classifying a list of secret metadata keys for a single SCM provider.
 * Operates strictly on secret key names (metadata only, never values).
 */
export interface ProviderSecretStatus {
  readonly entry: ScmProviderEntry;
  readonly hasDefault: boolean;
  readonly conventionKeys: readonly string[];
}

/**
 * Classifies a list of secret metadata key names for a given SCM provider into
 * whether the provider's default key is present and any convention-prefixed
 * keys (`GH_*`, `GL_*`, `ADO_*`, `BB_*`).
 */
export function matchProviderSecretKeys(
  entry: ScmProviderEntry,
  secretKeys: readonly string[]
): ProviderSecretStatus {
  let hasDefault = false;
  const conventionSet = new Set<string>();
  for (const key of secretKeys) {
    if (key === entry.defaultTokenEnv) {
      hasDefault = true;
    } else if (
      entry.tokenKeyPrefix &&
      key.startsWith(entry.tokenKeyPrefix) &&
      key.length > entry.tokenKeyPrefix.length
    ) {
      conventionSet.add(key);
    }
  }
  return {
    entry,
    hasDefault,
    conventionKeys: Array.from(conventionSet).sort(),
  };
}

/**
 * Builds a provider-native commit-pinned tree URL for a parsed SCM repository.
 * Returns null if the provider is unknown or commit is not a 40-char lowercase
 * hex SHA.
 */
export function scmCommitTreeUrl(
  repo: ParsedScmRepo,
  commit: string | undefined | null,
  subPath?: string
): string | null {
  if (!commit || !COMMIT_SHA_RE.test(commit)) return null;
  const cleanSub = subPath ? subPath.replace(/^\/+|\/+$/g, '') : '';

  switch (repo.provider) {
    case 'github': {
      if (repo.path.length !== 2) return null;
      const base = `https://${repo.host}/${repo.path[0]}/${repo.path[1]}/tree/${commit}`;
      return cleanSub ? `${base}/${cleanSub}` : base;
    }
    case 'gitlab': {
      if (repo.path.length < 2) return null;
      const base = `https://${repo.host}/${repo.path.join('/')}/-/tree/${commit}`;
      return cleanSub ? `${base}/${cleanSub}` : base;
    }
    case 'azuredevops': {
      if (repo.path.length !== 3) return null;
      const base = `https://${repo.host}/${repo.path[0]}/${repo.path[1]}/_git/${repo.path[2]}`;
      const params = new URLSearchParams();
      params.set('version', `GC${commit}`);
      if (cleanSub) {
        params.set('path', `/${cleanSub}`);
      }
      return `${base}?${params.toString()}`;
    }
    case 'bitbucket': {
      if (repo.path.length !== 2) return null;
      const base = `https://${repo.host}/${repo.path[0]}/${repo.path[1]}/src/${commit}`;
      return cleanSub ? `${base}/${cleanSub}` : base;
    }
    default:
      return null;
  }
}
