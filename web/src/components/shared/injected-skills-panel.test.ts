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
 * Tests for the directory batch-add flow in injected-skills-panel.ts.
 *
 * Four behaviours matter and are easy to regress:
 *
 *  1. The "Discover Skills from Directory" button is gated on the *normalized*
 *     URI, not the raw input, and only for github.com hosts. gh:// and skill://
 *     URIs are unambiguously single skills and must not offer discovery; a URL
 *     that stays https://github.com/ might be a directory, so discovery is
 *     offered alongside plain add.
 *  2. Hub scope must batch into exactly ONE PUT. Hub injected skills use a
 *     PUT-whole-list API, so a naive loop would issue N read-modify-writes.
 *  3. Project/user scope keeps using the per-item POST endpoint, once per URI —
 *     and that endpoint 409s on duplicates, so addEntries() must filter what is
 *     already present and must not abort the batch on the first failure.
 *  4. Discovery state must not survive a Cancel.
 *
 * Shoelace elements are not registered in this environment; they render as
 * unknown elements, which is enough to assert presence, attributes, and to
 * dispatch the sl-* events the component listens for.
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import {
  SCM_MULTI_PROVIDER_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';

/* eslint-disable @typescript-eslint/no-explicit-any */

let ScionInjectedSkillsPanel: any;

/** One recorded fetch call. */
interface Call {
  url: string;
  method: string;
  body: any;
}

/** Knobs for the fetch mock. All optional; defaults are the happy path. */
interface MockOptions {
  /** Response for POST /api/v1/skills/discover-directory. */
  discover?: { status: number; body: unknown };
  /** Deferred gate: when set, the discover response waits on this promise. */
  discoverGate?: Promise<void>;
  /** Per-skillUri status override for injected-skill POSTs (default 201). */
  postStatus?: Record<string, number>;
  /** Status for the hub PUT (default 200). */
  putStatus?: number;
  /** Entries returned by the list GET, in project/user wire shape. */
  entries?: Array<{ id: string; skillUri: string }>;
}

function jsonResponse(body: unknown, status: number): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

/**
 * Build a fetch mock that records every call and answers the endpoints the
 * panel touches: list GETs, project/user POSTs, hub PUTs, and the
 * discover-directory POST.
 */
function makeFetchMock(calls: Call[], opts: MockOptions = {}) {
  return async (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const href = requestUrl(url);
    const method = init?.method ?? 'GET';
    let parsed: any = undefined;
    if (init?.body) {
      try {
        parsed = JSON.parse(init.body as string);
      } catch {
        /* non-JSON body — ignore */
      }
    }
    calls.push({ url: href, method, body: parsed });

    if (href.includes('/skills/discover-directory')) {
      if (opts.discoverGate) await opts.discoverGate;
      const r = opts.discover ?? { status: 200, body: { skills: [], count: 0 } };
      return jsonResponse(r.body, r.status);
    }

    if (method === 'POST') {
      const status = opts.postStatus?.[parsed?.skillUri as string] ?? 201;
      if (status >= 400) {
        return jsonResponse({ error: { code: 'conflict', message: `rejected ${status}` } }, status);
      }
      return jsonResponse({ id: 'new-entry' }, status);
    }

    if (method === 'PUT') {
      const status = opts.putStatus ?? 200;
      if (status >= 400) {
        return jsonResponse({ error: { message: 'boom' } }, status);
      }
      return jsonResponse({}, status);
    }

    // Hub list GET and project/user list GET have different shapes; return both
    // keys so either read path finds the configured list.
    return jsonResponse({ entries: opts.entries ?? [], system: [], user_defined: [] }, 200);
  };
}

/** Wait until the panel's initial (or in-flight) load() has settled. */
async function settle(el: any): Promise<void> {
  await vi.waitFor(() => {
    if (el.loading) throw new Error('panel still loading');
  });
  await el.updateComplete;
}

/** Create the panel for a given scope and let its initial load() settle. */
async function createPanel(
  scope: 'project' | 'user' | 'hub',
  calls: Call[],
  opts: MockOptions = {}
) {
  vi.stubGlobal('fetch', vi.fn(makeFetchMock(calls, opts)));
  const el = document.createElement('scion-injected-skills-panel') as any;
  el.scope = scope;
  if (scope === 'project') el.scopeId = 'proj-1';
  document.body.appendChild(el);
  await settle(el);
  calls.length = 0; // Drop the initial load GET so assertions see only the action.
  return el;
}

/** Build a SkillRow the way load() would. */
function row(uri: string, readonly = false) {
  return {
    id: `id-${uri}`,
    uri,
    as: '',
    optional: false,
    sortOrder: 0,
    skillName: '',
    skillSlug: '',
    readonly,
  };
}

/** All <sl-button> labels currently in the panel's shadow DOM. */
function buttonLabels(el: any): string[] {
  return [...el.shadowRoot.querySelectorAll('sl-button')].map((b: any) =>
    (b.textContent ?? '').trim()
  );
}

const DISCOVER_LABEL = 'Discover Skills from Directory';

/** Open the add dialog in URI mode with the given input value. */
async function openUriDialog(el: any, uri: string) {
  el.dialogOpen = true;
  el.dialogMode = 'uri';
  el.dialogUri = uri;
  await el.updateComplete;
}

function cleanup() {
  document.body.innerHTML = '';
  resetServerFlagStateForTests();
  localStorage.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
}

describe('injected-skills-panel — discover button gating', () => {
  beforeAll(async () => {
    const mod = await import('./injected-skills-panel.js');
    ScionInjectedSkillsPanel = mod.ScionInjectedSkillsPanel;
    expect(ScionInjectedSkillsPanel).toBeDefined();
  });

  afterEach(cleanup);

  it('does not offer discovery for a gh:// URI', async () => {
    const el = await createPanel('project', []);
    el.dialogUri = 'gh://org/repo/my-skill@main';
    el.dialogTransformed = null;
    expect(el.showDiscoverButton).toBe(false);
  });

  it('does not offer discovery for a skill:// URI', async () => {
    const el = await createPanel('project', []);
    el.dialogUri = 'skill://scion/global/my-skill';
    el.dialogTransformed = null;
    expect(el.showDiscoverButton).toBe(false);
  });

  it('does not offer discovery when a GitHub URL normalizes to gh:// shorthand', async () => {
    const el = await createPanel('project', []);
    // A standard skills/ path collapses to gh://, so it is a single skill.
    el.dialogUri = 'https://github.com/org/repo/tree/main/skills/my-skill';
    el.dialogTransformed = 'gh://org/repo/my-skill@main';
    expect(el.showDiscoverButton).toBe(false);
  });

  it('offers discovery when the normalized result stays a github.com https:// URL', async () => {
    const el = await createPanel('project', []);
    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    el.dialogTransformed = null;
    expect(el.showDiscoverButton).toBe(true);
  });

  it('offers discovery for a custom-path URL that normalizes to a full https:// URL', async () => {
    const el = await createPanel('project', []);
    el.dialogUri = 'https://github.com/org/repo/tree/main/custom';
    el.dialogTransformed = 'https://github.com/org/repo/tree/main/custom';
    expect(el.showDiscoverButton).toBe(true);
  });

  it('does not offer discovery for a non-github https:// host', async () => {
    // The backend rejects anything but https://github.com/, so offering the
    // button here would only buy the user a round-trip to a 400.
    const el = await createPanel('project', []);
    el.dialogUri = 'https://gitlab.com/org/repo/tree/main/skills';
    el.dialogTransformed = null;
    expect(el.showDiscoverButton).toBe(false);
  });

  it('matches the github.com host case-insensitively', async () => {
    const el = await createPanel('project', []);
    el.dialogUri = 'HTTPS://GitHub.com/org/repo/tree/main/skills';
    el.dialogTransformed = null;
    expect(el.showDiscoverButton).toBe(true);
  });
});

describe('injected-skills-panel — discover button in the DOM', () => {
  beforeAll(async () => {
    await import('./injected-skills-panel.js');
  });

  afterEach(cleanup);

  it('renders the discover button for a GitHub directory URL in URI mode', async () => {
    const el = await createPanel('project', []);
    await openUriDialog(el, 'https://github.com/org/repo/tree/main/skills');
    expect(buttonLabels(el)).toContain(DISCOVER_LABEL);
  });

  it('omits the discover button for a gh:// URI', async () => {
    const el = await createPanel('project', []);
    await openUriDialog(el, 'gh://org/repo/my-skill@main');
    expect(buttonLabels(el)).not.toContain(DISCOVER_LABEL);
  });

  it('omits the discover button in skill-bank search mode', async () => {
    // Search mode picks a hub-bank skill by slug; there is no URL to probe.
    const el = await createPanel('project', []);
    el.dialogOpen = true;
    el.dialogMode = 'search';
    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el.updateComplete;
    expect(buttonLabels(el)).not.toContain(DISCOVER_LABEL);
  });

  it('shows the button once typing produces a directory URL', async () => {
    // Drive the real sl-input handler so normalizeSkillURIClient runs, rather
    // than setting dialogTransformed by hand and bypassing the gate under test.
    const el = await createPanel('project', []);
    el.dialogOpen = true;
    el.dialogMode = 'uri';
    await el.updateComplete;

    const input: any = el.shadowRoot.querySelector('sl-input[label="Skill URI"]');
    expect(input).toBeTruthy();

    // A standard skills/<name> path normalizes to gh:// — single skill, no button.
    input.value = 'https://github.com/org/repo/tree/main/skills/my-skill';
    input.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(el.dialogTransformed).toBe('gh://org/repo/my-skill@main');
    expect(buttonLabels(el)).not.toContain(DISCOVER_LABEL);

    // The parent directory stays https:// — offer discovery.
    input.value = 'https://github.com/org/repo/tree/main/skills';
    input.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(buttonLabels(el)).toContain(DISCOVER_LABEL);
  });
});

describe('injected-skills-panel — handleDiscoverDirectory', () => {
  beforeAll(async () => {
    await import('./injected-skills-panel.js');
  });

  afterEach(cleanup);

  it('opens the selection dialog with everything pre-selected on success', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls, {
      discover: {
        status: 200,
        body: {
          skills: [
            { uri: 'gh://org/repo/a@main', name: 'a' },
            { uri: 'gh://org/repo/b@main', name: 'b' },
          ],
          count: 2,
        },
      },
    });

    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el.handleDiscoverDirectory();

    expect(el.discoveryDialogOpen).toBe(true);
    expect(el.discoveredSkills).toHaveLength(2);
    expect([...el.selectedSkillURIs].sort()).toEqual([
      'gh://org/repo/a@main',
      'gh://org/repo/b@main',
    ]);
    expect(el.discoveryError).toBeNull();
  });

  it('sends projectId for project scope', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls, {
      discover: {
        status: 200,
        body: { skills: [{ uri: 'gh://org/repo/a@main', name: 'a' }], count: 1 },
      },
    });
    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el.handleDiscoverDirectory();

    const discover = calls.find((c) => c.url.includes('discover-directory'));
    expect(discover?.body.projectId).toBe('proj-1');
  });

  it('sends no projectId for hub scope', async () => {
    const calls: Call[] = [];
    const el = await createPanel('hub', calls, {
      discover: {
        status: 200,
        body: { skills: [{ uri: 'gh://org/repo/a@main', name: 'a' }], count: 1 },
      },
    });
    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el.handleDiscoverDirectory();

    const discover = calls.find((c) => c.url.includes('discover-directory'));
    expect(discover?.body.projectId).toBeUndefined();
    expect(discover?.body.sourceUrl).toBe('https://github.com/org/repo/tree/main/skills');
  });

  it('sends no projectId for user scope', async () => {
    // User scope has no project credentials to spend; the hub does an
    // unauthenticated fetch of a public repo.
    const calls: Call[] = [];
    const el = await createPanel('user', calls, {
      discover: {
        status: 200,
        body: { skills: [{ uri: 'gh://org/repo/a@main', name: 'a' }], count: 1 },
      },
    });
    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el.handleDiscoverDirectory();

    const discover = calls.find((c) => c.url.includes('discover-directory'));
    expect(discover?.body.projectId).toBeUndefined();
  });

  it('posts the raw directory URL, not the normalized form', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls, {
      discover: {
        status: 200,
        body: { skills: [{ uri: 'gh://org/repo/a@main', name: 'a' }], count: 1 },
      },
    });
    el.dialogUri = 'https://github.com/org/repo/tree/main/custom/dir';
    el.dialogTransformed = 'https://github.com/org/repo/tree/main/custom/dir';
    await el.handleDiscoverDirectory();

    const discover = calls.find((c) => c.url.includes('discover-directory'));
    expect(discover?.body.sourceUrl).toBe('https://github.com/org/repo/tree/main/custom/dir');
  });

  it('surfaces a backend error inline and does not open the selection dialog', async () => {
    const el = await createPanel('project', [], {
      discover: {
        status: 400,
        body: { error: { code: 'discover_failed', message: 'no skills found at ...' } },
      },
    });

    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el.handleDiscoverDirectory();

    expect(el.discoveryDialogOpen).toBe(false);
    expect(el.discoveryError).toBeTruthy();
  });

  it('treats an empty skills array as an error, not an empty dialog', async () => {
    const el = await createPanel('project', [], {
      discover: { status: 200, body: { skills: [], count: 0 } },
    });

    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el.handleDiscoverDirectory();

    expect(el.discoveryDialogOpen).toBe(false);
    expect(el.discoveryError).toBe('No skills found at this URL.');
  });

  it('does not call the backend for an empty URI', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls);
    el.dialogUri = '   ';
    await el.handleDiscoverDirectory();

    expect(calls.filter((c) => c.url.includes('discover-directory'))).toHaveLength(0);
    expect(el.discoveryError).toBeTruthy();
  });

  it('captures the backend skipped[] list and explains it in the dialog', async () => {
    // The backend reports child directories it passed over (no SKILL.md, or an
    // unsafe name). Without surfacing them, a folder the user expected simply
    // vanishes from the list with no explanation.
    const el = await createPanel('project', [], {
      discover: {
        status: 200,
        body: {
          skills: [{ uri: 'gh://org/repo/a@main', name: 'a' }],
          skipped: ['not-a-skill'],
          count: 1,
        },
      },
    });

    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el.handleDiscoverDirectory();
    await el.updateComplete;

    expect(el.skippedSkillNames).toEqual(['not-a-skill']);
    const note = el.shadowRoot.querySelector('.discovery-skipped-note');
    expect(note).toBeTruthy();
    // Collapse the template's incidental whitespace before matching.
    expect(note.textContent.replace(/\s+/g, ' ').trim()).toBe(
      '1 folder not recognized as skills was skipped.'
    );
  });

  it('pluralizes the skipped note and omits it when nothing was skipped', async () => {
    const el = await createPanel('project', [], {
      discover: {
        status: 200,
        body: {
          skills: [{ uri: 'gh://org/repo/a@main', name: 'a' }],
          skipped: ['not-a-skill', 'docs'],
          count: 1,
        },
      },
    });
    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el.handleDiscoverDirectory();
    await el.updateComplete;

    expect(
      el.shadowRoot.querySelector('.discovery-skipped-note').textContent.replace(/\s+/g, ' ').trim()
    ).toBe('2 folders not recognized as skills were skipped.');

    // A response with no skipped[] must not render an empty note.
    const clean = await createPanel('project', [], {
      discover: {
        status: 200,
        body: { skills: [{ uri: 'gh://org/repo/a@main', name: 'a' }], count: 1 },
      },
    });
    clean.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await clean.handleDiscoverDirectory();
    await clean.updateComplete;

    expect(clean.skippedSkillNames).toEqual([]);
    expect(clean.shadowRoot.querySelector('.discovery-skipped-note')).toBeNull();
  });

  it('holds discoveryLoading for the duration of the probe, on success and on failure', async () => {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });

    const el = await createPanel('project', [], {
      discoverGate: gate,
      discover: {
        status: 200,
        body: { skills: [{ uri: 'gh://org/repo/a@main', name: 'a' }], count: 1 },
      },
    });
    el.dialogUri = 'https://github.com/org/repo/tree/main/skills';

    const inFlight = el.handleDiscoverDirectory();
    expect(el.discoveryLoading).toBe(true);
    release();
    await inFlight;
    expect(el.discoveryLoading).toBe(false);

    // Same guarantee on the error path.
    const failing: Call[] = [];
    const el2 = await createPanel('project', failing, {
      discover: { status: 500, body: { error: { message: 'boom' } } },
    });
    el2.dialogUri = 'https://github.com/org/repo/tree/main/skills';
    await el2.handleDiscoverDirectory();
    expect(el2.discoveryLoading).toBe(false);
    expect(el2.discoveryError).toBeTruthy();
  });
});

describe('injected-skills-panel — selection dialog interaction', () => {
  beforeAll(async () => {
    await import('./injected-skills-panel.js');
  });

  afterEach(cleanup);

  /** Mount a panel with the selection dialog open over three discovered skills. */
  async function withSelection(calls: Call[], scope: 'project' | 'hub' = 'project') {
    const el = await createPanel(scope, calls);
    el.discoveredSkills = [
      { uri: 'gh://org/repo/a@main', name: 'a' },
      { uri: 'gh://org/repo/b@main', name: 'b' },
      { uri: 'gh://org/repo/c@main', name: 'c' },
    ];
    el.selectedSkillURIs = new Set(el.discoveredSkills.map((s: any) => s.uri));
    el.discoveryDialogOpen = true;
    await el.updateComplete;
    return el;
  }

  function selectAllCheckbox(el: any) {
    return el.shadowRoot.querySelector('.selection-header sl-checkbox');
  }

  function skillCheckboxes(el: any) {
    return [...el.shadowRoot.querySelectorAll('.selection-item sl-checkbox')];
  }

  it('Select All clears and restores the whole selection', async () => {
    const el = await withSelection([]);
    const header: any = selectAllCheckbox(el);
    expect(header).toBeTruthy();

    header.checked = false;
    header.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    expect(el.selectedSkillURIs.size).toBe(0);

    header.checked = true;
    header.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    expect(el.selectedSkillURIs.size).toBe(3);
  });

  it('marks Select All indeterminate when only some skills are selected', async () => {
    const el = await withSelection([]);
    expect(selectAllCheckbox(el).hasAttribute('indeterminate')).toBe(false);

    const [first]: any[] = skillCheckboxes(el);
    first.checked = false;
    first.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    expect(el.selectedSkillURIs.size).toBe(2);
    expect(selectAllCheckbox(el).hasAttribute('indeterminate')).toBe(true);
  });

  it('toggling one skill assigns a new Set instance so Lit re-renders', async () => {
    const el = await withSelection([]);
    const before = el.selectedSkillURIs;

    const [first]: any[] = skillCheckboxes(el);
    first.checked = false;
    first.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    expect(el.selectedSkillURIs).not.toBe(before);
    expect(el.selectedSkillURIs.has('gh://org/repo/a@main')).toBe(false);

    first.checked = true;
    first.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    expect(el.selectedSkillURIs.has('gh://org/repo/a@main')).toBe(true);
  });

  it('closing the selection dialog makes no network calls', async () => {
    const calls: Call[] = [];
    const el = await withSelection(calls);

    const dialog = el.shadowRoot.querySelector('sl-dialog[label="Select Skills to Add"]');
    expect(dialog).toBeTruthy();
    dialog.dispatchEvent(new Event('sl-request-close'));
    await el.updateComplete;

    expect(el.discoveryDialogOpen).toBe(false);
    expect(calls).toHaveLength(0);
  });
});

describe('injected-skills-panel — addEntries batching', () => {
  beforeAll(async () => {
    await import('./injected-skills-panel.js');
  });

  afterEach(cleanup);

  it('hub scope writes all selected skills in exactly one PUT', async () => {
    const calls: Call[] = [];
    const el = await createPanel('hub', calls);

    // Pretend the hub already holds one system entry and one user entry: the
    // PUT must preserve the user entry and drop the readonly system one.
    el.rows = [row('skill://sys/one', true), row('gh://org/repo/existing@main')];

    await el.addEntries(['gh://org/repo/a@main', 'gh://org/repo/b@main', 'gh://org/repo/c@main']);

    const puts = calls.filter((c) => c.method === 'PUT');
    expect(puts).toHaveLength(1);
    expect(puts[0].url).toContain('/api/v1/hub/settings/injected-skills');
    expect(puts[0].body.user_defined.map((r: any) => r.uri)).toEqual([
      'gh://org/repo/existing@main',
      'gh://org/repo/a@main',
      'gh://org/repo/b@main',
      'gh://org/repo/c@main',
    ]);
    // No per-item POSTs for hub scope.
    expect(calls.filter((c) => c.method === 'POST')).toHaveLength(0);
  });

  it('hub scope does not duplicate a URI that is already present', async () => {
    // setHubInjectedSkills stores whatever list it is handed, so a re-discovery
    // of the same directory would otherwise append the same URI twice.
    const calls: Call[] = [];
    const el = await createPanel('hub', calls);
    el.rows = [row('gh://org/repo/a@main')];

    await el.addEntries(['gh://org/repo/a@main', 'gh://org/repo/b@main']);

    const puts = calls.filter((c) => c.method === 'PUT');
    expect(puts).toHaveLength(1);
    expect(puts[0].body.user_defined.map((r: any) => r.uri)).toEqual([
      'gh://org/repo/a@main',
      'gh://org/repo/b@main',
    ]);
  });

  it('project scope issues one POST per selected skill', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls);

    await el.addEntries(['gh://org/repo/a@main', 'gh://org/repo/b@main']);

    const posts = calls.filter((c) => c.method === 'POST');
    expect(posts).toHaveLength(2);
    expect(posts.map((p) => p.body.skillUri)).toEqual([
      'gh://org/repo/a@main',
      'gh://org/repo/b@main',
    ]);
    expect(posts[0].url).toContain('/api/v1/projects/proj-1/injected-skills');
    expect(calls.filter((c) => c.method === 'PUT')).toHaveLength(0);
  });

  it('project scope skips URIs already present rather than POSTing a guaranteed 409', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls);
    el.rows = [row('gh://org/repo/a@main')];

    await el.addEntries(['gh://org/repo/a@main', 'gh://org/repo/b@main']);

    const posts = calls.filter((c) => c.method === 'POST');
    expect(posts).toHaveLength(1);
    expect(posts[0].body.skillUri).toBe('gh://org/repo/b@main');
  });

  it('user scope issues one POST per selected skill', async () => {
    const calls: Call[] = [];
    const el = await createPanel('user', calls);

    await el.addEntries(['gh://org/repo/a@main']);

    const posts = calls.filter((c) => c.method === 'POST');
    expect(posts).toHaveLength(1);
    expect(posts[0].url).toContain('/api/v1/users/me/injected-skills');
  });

  it('makes no network calls for an empty URI list', async () => {
    const calls: Call[] = [];
    const el = await createPanel('hub', calls);

    await el.addEntries([]);

    expect(calls).toHaveLength(0);
  });

  it('keeps going past a 409 and reports the failure at the end', async () => {
    // The injected-skill POST endpoint returns 409 on a duplicate skillUri. A
    // loop that aborts on the first failure would leave a partial add that can
    // never be retried, because the skills that did land 409 on the next try.
    const calls: Call[] = [];
    const el = await createPanel('project', calls, {
      postStatus: { 'gh://org/repo/a@main': 409 },
    });

    await expect(
      el.addEntries(['gh://org/repo/a@main', 'gh://org/repo/b@main', 'gh://org/repo/c@main'])
    ).rejects.toThrow(/1 of 3/);

    const posts = calls.filter((c) => c.method === 'POST');
    expect(posts.map((p) => p.body.skillUri)).toEqual([
      'gh://org/repo/a@main',
      'gh://org/repo/b@main',
      'gh://org/repo/c@main',
    ]);
  });

  it('attempts every URI even when one POST fails with a 500', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls, {
      postStatus: { 'gh://org/repo/b@main': 500 },
    });

    await expect(
      el.addEntries(['gh://org/repo/a@main', 'gh://org/repo/b@main', 'gh://org/repo/c@main'])
    ).rejects.toThrow(/gh:\/\/org\/repo\/b@main/);

    const posts = calls.filter((c) => c.method === 'POST');
    expect(posts).toHaveLength(3);
  });
});

describe('injected-skills-panel — handleDiscoveryConfirm', () => {
  beforeAll(async () => {
    await import('./injected-skills-panel.js');
  });

  afterEach(cleanup);

  it('adds the selected skills and closes both dialogs', async () => {
    const calls: Call[] = [];
    const el = await createPanel('hub', calls);

    el.dialogOpen = true;
    el.discoveryDialogOpen = true;
    el.discoveredSkills = [
      { uri: 'gh://org/repo/a@main', name: 'a' },
      { uri: 'gh://org/repo/b@main', name: 'b' },
    ];
    el.selectedSkillURIs = new Set(['gh://org/repo/a@main']);

    await el.handleDiscoveryConfirm();

    const puts = calls.filter((c) => c.method === 'PUT');
    expect(puts).toHaveLength(1);
    expect(puts[0].body.user_defined.map((r: any) => r.uri)).toEqual(['gh://org/repo/a@main']);
    expect(el.discoveryDialogOpen).toBe(false);
    expect(el.dialogOpen).toBe(false);
  });

  it('keeps the selection dialog open and shows the error when the add fails', async () => {
    const calls: Call[] = [];
    const el = await createPanel('hub', calls, { putStatus: 500 });

    el.dialogOpen = true;
    el.discoveryDialogOpen = true;
    el.discoveredSkills = [{ uri: 'gh://org/repo/a@main', name: 'a' }];
    el.selectedSkillURIs = new Set(['gh://org/repo/a@main']);

    await el.handleDiscoveryConfirm();

    expect(el.discoveryDialogOpen).toBe(true);
    expect(el.discoveryError).toBeTruthy();
  });

  it('closes both dialogs silently when every selected URI is already present', async () => {
    // addEntries() returns early when nothing is fresh, so no request is made.
    // That is intentional — an all-duplicates batch has nothing to write — but
    // the silence is easy to break by accident, so pin it.
    const calls: Call[] = [];
    const el = await createPanel('hub', calls);

    el.rows = [row('gh://org/repo/a@main'), row('gh://org/repo/b@main')];
    el.dialogOpen = true;
    el.discoveryDialogOpen = true;
    el.discoveredSkills = [
      { uri: 'gh://org/repo/a@main', name: 'a' },
      { uri: 'gh://org/repo/b@main', name: 'b' },
    ];
    el.selectedSkillURIs = new Set(el.discoveredSkills.map((s: any) => s.uri));

    await el.handleDiscoveryConfirm();

    expect(calls).toHaveLength(0);
    expect(el.discoveryDialogOpen).toBe(false);
    expect(el.dialogOpen).toBe(false);
    expect(el.discoveryError).toBeNull();
    expect(el.discoveryLoading).toBe(false);
  });

  it('reports a partial project-scope batch without losing the successful adds', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls, {
      postStatus: { 'gh://org/repo/b@main': 409 },
    });

    el.dialogOpen = true;
    el.discoveryDialogOpen = true;
    el.discoveredSkills = [
      { uri: 'gh://org/repo/a@main', name: 'a' },
      { uri: 'gh://org/repo/b@main', name: 'b' },
      { uri: 'gh://org/repo/c@main', name: 'c' },
    ];
    el.selectedSkillURIs = new Set(el.discoveredSkills.map((s: any) => s.uri));

    await el.handleDiscoveryConfirm();

    // a and c landed; the dialog stays open naming b.
    expect(calls.filter((c) => c.method === 'POST')).toHaveLength(3);
    expect(el.discoveryDialogOpen).toBe(true);
    expect(el.discoveryError).toContain('gh://org/repo/b@main');
    expect(el.discoveryLoading).toBe(false);
  });
});

describe('injected-skills-panel — discovery state lifecycle', () => {
  beforeAll(async () => {
    await import('./injected-skills-panel.js');
  });

  afterEach(cleanup);

  it('openDialog() clears stale discovery state', async () => {
    const el = await createPanel('project', []);
    el.discoveryError = 'stale error';
    el.discoveredSkills = [{ uri: 'gh://org/repo/a@main', name: 'a' }];
    el.skippedSkillNames = ['stale-folder'];
    el.selectedSkillURIs = new Set(['gh://org/repo/a@main']);
    el.discoveryDialogOpen = true;

    el.openDialog();

    expect(el.discoveryError).toBeNull();
    expect(el.discoveredSkills).toEqual([]);
    expect(el.skippedSkillNames).toEqual([]);
    expect(el.selectedSkillURIs.size).toBe(0);
    expect(el.discoveryDialogOpen).toBe(false);
    expect(el.dialogOpen).toBe(true);
  });

  it('closeDialog() clears discovery state so a Cancel does not leave a stale error', async () => {
    const el = await createPanel('project', []);
    el.dialogOpen = true;
    el.discoveryError = 'no skills found at ...';
    el.discoveredSkills = [{ uri: 'gh://org/repo/a@main', name: 'a' }];
    el.skippedSkillNames = ['stale-folder'];

    el.closeDialog();

    expect(el.dialogOpen).toBe(false);
    expect(el.discoveryError).toBeNull();
    expect(el.discoveredSkills).toEqual([]);
    expect(el.skippedSkillNames).toEqual([]);
  });
});

// ── Picker (search-mode) URI generation ───────────────────────────────────
//
// Regression test for https://github.com/ptone/scion/issues/582:
// The skill picker previously generated `skill://<slug>` which was rejected
// by ParseSkillURI (treated the single segment as a registry, not a name).
// The fix generates `skill://scion/<slug>` — the canonical two-segment form.

describe('injected-skills-panel — search-mode picker URI', () => {
  beforeAll(async () => {
    await import('./injected-skills-panel.js');
  });

  afterEach(cleanup);

  it('generates skill://scion/<slug> when adding a skill from the picker', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls);

    // Simulate selecting a skill in the search dialog.
    el.dialogOpen = true;
    el.dialogMode = 'search';
    el.dialogSelectedSkill = {
      id: 'test-id',
      name: 'Security Audit',
      slug: 'security-audit',
      scope: 'global',
      status: 'active',
      created: '2026-01-01',
      updated: '2026-01-01',
    };
    await el.updateComplete;

    // Trigger handleAddSkill via the method (it expects an Event with
    // preventDefault).
    await el.handleAddSkill(new Event('submit', { cancelable: true }));

    // The POST must contain the canonical two-segment URI.
    const posts = calls.filter((c: Call) => c.method === 'POST');
    expect(posts).toHaveLength(1);
    expect(posts[0].body.skillUri).toBe('skill://scion/security-audit');
  });

  it('does NOT generate the old skill://<slug> form (regression guard)', async () => {
    const calls: Call[] = [];
    const el = await createPanel('hub', calls);

    el.dialogOpen = true;
    el.dialogMode = 'search';
    el.dialogSelectedSkill = {
      id: 'test-id-2',
      name: 'Code Review',
      slug: 'code-review',
      scope: 'global',
      status: 'active',
      created: '2026-01-01',
      updated: '2026-01-01',
    };
    await el.updateComplete;

    await el.handleAddSkill(new Event('submit', { cancelable: true }));

    // Hub scope uses PUT. The user_defined array must contain the canonical URI.
    const puts = calls.filter((c: Call) => c.method === 'PUT');
    expect(puts).toHaveLength(1);
    const uris: string[] = puts[0].body.user_defined.map((r: any) => r.uri);
    expect(uris).toContain('skill://scion/code-review');
    // The old form must NOT appear.
    expect(uris).not.toContain('skill://code-review');
  });

  it('sets dialogError when no skill is selected', async () => {
    const calls: Call[] = [];
    const el = await createPanel('project', calls);

    el.dialogOpen = true;
    el.dialogMode = 'search';
    el.dialogSelectedSkill = null;
    await el.updateComplete;

    await el.handleAddSkill(new Event('submit', { cancelable: true }));

    expect(el.dialogError).toBe('Please select a skill from the search results');
    // No network calls should have been made.
    expect(calls.filter((c: Call) => c.method === 'POST')).toHaveLength(0);
  });

  it('uses canonical skill://scion/global/<name> in URI-mode input placeholder', async () => {
    const el = await createPanel('project', []);
    el.dialogOpen = true;
    el.dialogMode = 'uri';
    await el.updateComplete;

    const input = el.shadowRoot?.querySelector('sl-input[label="Skill URI"]');
    expect(input).not.toBeNull();
    const placeholder = input?.getAttribute('placeholder') ?? '';
    expect(placeholder).toContain('skill://scion/global/my-skill');
    expect(placeholder).not.toContain('skill://global/my-skill');
    expect(placeholder).not.toContain('skill://scion/core/');
  });
});

describe('injected-skills-panel — Skills icon', () => {
  beforeAll(async () => {
    await import('./injected-skills-panel.js');
  });

  afterEach(cleanup);

  it('uses the book icon in the empty state', async () => {
    const el = await createPanel('project', [], { entries: [] });

    const icon = el.shadowRoot?.querySelector('.empty-state sl-icon');
    expect(icon?.getAttribute('name')).toBe('book');
  });

  it('uses the book icon for skill search results in the add dialog', async () => {
    const el = await createPanel('project', [], { entries: [] });
    el.dialogOpen = true;
    el.dialogMode = 'search';
    el.dialogSkillResults = [
      {
        id: 'skill-1',
        name: 'Code Review',
        slug: 'code-review',
        scope: 'global',
        status: 'active',
        created: '2026-01-01',
        updated: '2026-01-01',
      },
    ];
    await el.updateComplete;

    const icon = el.shadowRoot?.querySelector('.search-result-item sl-icon');
    expect(icon?.getAttribute('name')).toBe('book');
  });
});

describe('injected-skills-panel — multi-provider URI normalization (mirrors P5)', () => {
  let normalizeSkillURIClient: typeof import('./injected-skills-panel.js').normalizeSkillURIClient;
  let NESTED_GITLAB_GROUP_HINT: string;
  let skillUriProvider: typeof import('./injected-skills-panel.js').skillUriProvider;
  let splitMiddleTruncatedUri: typeof import('./injected-skills-panel.js').splitMiddleTruncatedUri;

  const SHA = 'a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2';

  beforeAll(async () => {
    const mod = await import('./injected-skills-panel.js');
    normalizeSkillURIClient = mod.normalizeSkillURIClient;
    NESTED_GITLAB_GROUP_HINT = mod.NESTED_GITLAB_GROUP_HINT;
    skillUriProvider = mod.skillUriProvider;
    splitMiddleTruncatedUri = mod.splitMiddleTruncatedUri;
  });

  afterEach(cleanup);

  const grammarCases: Array<{
    name: string;
    input: string;
    want?: string;
    wantErr?: string;
  }> = [
    // ── GitLab shorthand ────────────────────────────────────────────────
    {
      name: 'gl depth 2 no ref',
      input: 'gl://group/project/my-skill',
      want: 'gl://group/project/my-skill',
    },
    {
      name: 'gl depth 2 with explicit double slash canonicalizes',
      input: 'gl://group/project//my-skill',
      want: 'gl://group/project/my-skill',
    },
    {
      name: 'gl depth 2 with ref and token',
      input: 'gl://group/project/my-skill@v1.0?token=GL_CUSTOM',
      want: 'gl://group/project/my-skill@v1.0?token=GL_CUSTOM',
    },
    {
      name: 'gl nested depth 3 with double slash',
      input: 'gl://a/b/c//my-skill@v1',
      want: 'gl://a/b/c//my-skill@v1',
    },
    {
      name: 'gl nested depth 4 with double slash and token',
      input: `gl://org/div/team/repo//my-skill@${SHA}?token=GL_TEAM`,
      want: `gl://org/div/team/repo//my-skill@${SHA}?token=GL_TEAM`,
    },
    {
      name: 'gl nested with slashed branch ref',
      input: 'gl://a/b/c//my-skill@release/v1',
      want: 'gl://a/b/c//my-skill@release/v1',
    },
    {
      name: 'gl spaced and non-ASCII skill name',
      input: 'gl://group/project/café skill@main',
      want: 'gl://group/project/café skill@main',
    },
    {
      name: 'gl nested >3 segments without double slash rejected with fixed hint',
      input: 'gl://a/b/c/d',
      wantErr: "nested GitLab groups need '//' before the skill name",
    },
    {
      name: 'gl nested >3 segments with ref without double slash rejected with fixed hint',
      input: 'gl://a/b/c/skill@v1',
      wantErr: "nested GitLab groups need '//' before the skill name",
    },
    {
      name: 'gl too few segments',
      input: 'gl://group/project',
      wantErr: 'expected gl://group/project/skill',
    },
    {
      name: 'gl single repo segment before double slash',
      input: 'gl://group//skill',
      wantErr: "expected at least group/project before '//'",
    },
    {
      name: 'gl multiple double slashes',
      input: 'gl://a/b//c//skill',
      wantErr: "multiple '//' delimiters",
    },
    {
      name: 'gl multi-segment skill after double slash',
      input: 'gl://a/b/c//sub/skill',
      wantErr: 'single segment',
    },
    {
      name: 'gl invalid repo segment',
      input: 'gl://a/../c//skill',
      wantErr: 'invalid repository segment',
    },
    {
      name: 'gl empty ref',
      input: 'gl://a/b/skill@',
      wantErr: 'invalid ref',
    },
    {
      name: 'gl fragment rejected',
      input: 'gl://a/b/skill#frag',
      wantErr: 'fragments are not supported',
    },
    {
      name: 'gl bad token secret name',
      input: 'gl://a/b/skill?token=glpat-secret',
      wantErr: 'must match [A-Z][A-Z0-9_]*',
    },

    // ── GitLab web URLs ─────────────────────────────────────────────────
    {
      name: 'gitlab web URL depth 2 skills/ canonicalizes to gl://',
      input: 'https://gitlab.com/group/project/-/tree/main/skills/my-skill',
      want: 'gl://group/project/my-skill@main',
    },
    {
      name: 'gitlab web URL nested skills/ canonicalizes to gl:// with //',
      input: 'https://gitlab.com/group/sub/project/-/tree/v2/skills/my-skill?token=GL_TOK',
      want: 'gl://group/sub/project//my-skill@v2?token=GL_TOK',
    },
    {
      name: 'gitlab web URL with ref_type=heads stripped',
      input: 'https://gitlab.com/group/project/-/tree/main/skills/my-skill?ref_type=heads',
      want: 'gl://group/project/my-skill@main',
    },
    {
      name: 'gitlab web URL blob strips filename and canonicalizes',
      input: 'https://gitlab.com/group/sub/project/-/blob/main/skills/my-skill/SKILL.md',
      want: 'gl://group/sub/project//my-skill@main',
    },
    {
      name: 'gitlab web URL custom path kept as canonical https',
      input: 'https://GitLab.com/group/sub/project/-/tree/main/custom/dir/my-skill?token=GL_TOK',
      want: 'https://gitlab.com/group/sub/project/-/tree/main/custom/dir/my-skill?token=GL_TOK',
    },
    {
      name: 'gitlab web URL spaced and non-ASCII skill',
      input: 'https://gitlab.com/group/project/-/tree/main/skills/café skill',
      want: 'gl://group/project/café skill@main',
    },
    {
      name: 'gitlab bare repo URL rejected',
      input: 'https://gitlab.com/group/project',
      wantErr: 'Invalid GitLab URL',
    },
    {
      name: 'gitlab URL with userinfo rejected',
      input: 'https://oauth2:secret@gitlab.com/group/project/-/tree/main/skills/my-skill',
      wantErr: 'username or password',
    },

    // ── Azure DevOps shorthand ──────────────────────────────────────────
    {
      name: 'ado depth 3 no ref',
      input: 'ado://org/proj/repo/my-skill',
      want: 'ado://org/proj/repo/my-skill',
    },
    {
      name: 'ado depth 3 with explicit double slash canonicalizes',
      input: 'ado://org/proj/repo//my-skill@main?token=ADO_TOK',
      want: 'ado://org/proj/repo/my-skill@main?token=ADO_TOK',
    },
    {
      name: 'ado too few segments',
      input: 'ado://org/proj/my-skill',
      wantErr: 'expected ado://org/project/repo/skill',
    },
    {
      name: 'ado too many segments',
      input: 'ado://org/proj/repo/extra/my-skill',
      wantErr: 'expected ado://org/project/repo/skill',
    },

    // ── Azure DevOps web URLs ───────────────────────────────────────────
    {
      name: 'ado web URL skills/ with GB branch canonicalizes to ado://',
      input: 'https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=GBmain',
      want: 'ado://org/proj/repo/my-skill@main',
    },
    {
      name: 'ado web URL skills/ without version canonicalizes to ado:// without ref',
      input: 'https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&token=ADO_TOK',
      want: 'ado://org/proj/repo/my-skill?token=ADO_TOK',
    },
    {
      name: 'ado web URL skills/ with GT tag',
      input: 'https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=GTv1.2.3',
      want: 'ado://org/proj/repo/my-skill@v1.2.3',
    },
    {
      name: 'ado web URL legacy visualstudio.com canonicalizes to ado://',
      input: `https://myorg.visualstudio.com/DefaultCollection/myproj/_git/myrepo?path=/skills/my-skill&version=GC${SHA}`,
      want: `ado://myorg/myproj/myrepo/my-skill@${SHA}`,
    },
    {
      name: 'ado web URL custom path kept as canonical https',
      input:
        'https://dev.azure.com/org/proj/_git/repo?path=/custom/dir/my%20skill&version=GBmain&token=ADO_TOK',
      want: 'https://dev.azure.com/org/proj/_git/repo?path=/custom/dir/my%20skill&version=GBmain&token=ADO_TOK',
    },
    {
      name: 'ado web URL spaced and non-ASCII skill in skills/ canonicalizes to ado://',
      input:
        'https://dev.azure.com/org/proj/_git/repo?path=%2Fskills%2Fcaf%C3%A9+skill&version=GBmain',
      want: 'ado://org/proj/repo/café skill@main',
    },
    {
      name: 'ado web URL missing path rejected',
      input: 'https://dev.azure.com/org/proj/_git/repo?version=GBmain',
      wantErr: 'missing required path',
    },
    {
      name: 'ado web URL bad version rejected',
      input: 'https://dev.azure.com/org/proj/_git/repo?path=/skills/a&version=GXmain',
      wantErr: 'invalid version',
    },

    // ── Bitbucket shorthand ─────────────────────────────────────────────
    {
      name: 'bb depth 2 no ref',
      input: 'bb://ws/repo/my-skill',
      want: 'bb://ws/repo/my-skill',
    },
    {
      name: 'bb depth 2 with explicit double slash canonicalizes',
      input: 'bb://ws/repo//my-skill@main?token=BB_TOK',
      want: 'bb://ws/repo/my-skill@main?token=BB_TOK',
    },
    {
      name: 'bb too few segments',
      input: 'bb://ws/my-skill',
      wantErr: 'expected bb://workspace/repo/skill',
    },
    {
      name: 'bb too many segments',
      input: 'bb://ws/repo/extra/my-skill',
      wantErr: 'expected bb://workspace/repo/skill',
    },

    // ── Bitbucket web URLs ──────────────────────────────────────────────
    {
      name: 'bitbucket web URL skills/ canonicalizes to bb://',
      input: 'https://bitbucket.org/ws/repo/src/main/skills/my-skill?token=BB_TOK',
      want: 'bb://ws/repo/my-skill@main?token=BB_TOK',
    },
    {
      name: 'bitbucket web URL custom path kept as canonical https',
      input: 'https://Bitbucket.org/ws/repo/src/main/custom/my-skill',
      want: 'https://bitbucket.org/ws/repo/src/main/custom/my-skill',
    },
    {
      name: 'bitbucket web URL spaced and non-ASCII skill',
      input: 'https://bitbucket.org/ws/repo/src/main/skills/café skill',
      want: 'bb://ws/repo/café skill@main',
    },
    {
      name: 'bitbucket bare repo URL rejected',
      input: 'https://bitbucket.org/ws/repo',
      wantErr: 'Invalid Bitbucket URL',
    },
  ];

  for (const tc of grammarCases) {
    it(tc.name, () => {
      if (tc.wantErr) {
        expect(() => normalizeSkillURIClient(tc.input, true)).toThrow(tc.wantErr);
      } else {
        const res = normalizeSkillURIClient(tc.input, true);
        expect(res.canonical).toBe(tc.want);
        // Idempotency check
        const roundTrip = normalizeSkillURIClient(res.canonical, true);
        expect(roundTrip.canonical).toBe(res.canonical);
      }
    });
  }

  it('exports the exact nested GitLab group hint constant', () => {
    expect(NESTED_GITLAB_GROUP_HINT).toBe("nested GitLab groups need '//' before the skill name");
  });

  it('never echoes query values or userinfo in multi-provider errors', () => {
    const secret = 's3cr3tVal99';
    const inputs = [
      `gl://a/b/skill?token=${secret}`,
      `gl://a/b/skill?${secret}=1`,
      `ado://o/p/r/skill?token=${secret}`,
      `bb://w/r/skill?token=${secret}`,
      `https://oauth2:${secret}@gitlab.com/a/b/-/tree/main/skills/s`,
      `https://gitlab.com/a/b/-/tree/main/skills/s?${secret}=1`,
      `https://dev.azure.com/o/p/_git/r?path=/skills/s&${secret}=1`,
      `https://dev.azure.com/o/p/_git/r?path=/skills/s&token=${secret}`,
      `https://bitbucket.org/w/r/src/main/skills/s?token=${secret}`,
    ];
    for (const input of inputs) {
      let caught: Error | null = null;
      try {
        normalizeSkillURIClient(input, true);
      } catch (err) {
        caught = err as Error;
      }
      expect(caught, `expected error for ${input}`).not.toBeNull();
      expect(caught!.message).not.toContain(secret);
    }
  });

  it('rejects encoded delimiters in GitLab and Bitbucket paths without echoing them', () => {
    const cases = [
      {
        input: 'https://gitlab.com/g/p/-/tree/main/catalog/b%3Ftoken=GL_PROD',
        forbid: ['GL_PROD', 'b%3F', 'b?', 'catalog'],
      },
      {
        input: 'https://gitlab.com/g/p/-/tree/main/catalog/b%23frag',
        forbid: ['frag', 'b%23', 'b#', 'catalog'],
      },
      {
        input: 'https://bitbucket.org/ws/r/src/main/catalog/b%3Ftoken=BB_PROD',
        forbid: ['BB_PROD', 'b%3F', 'b?', 'catalog'],
      },
      {
        input: 'https://bitbucket.org/ws/r/src/main/catalog/b%23frag',
        forbid: ['frag', 'b%23', 'b#', 'catalog'],
      },
    ];
    for (const tc of cases) {
      let caught: Error | null = null;
      try {
        normalizeSkillURIClient(tc.input, true);
      } catch (err) {
        caught = err as Error;
      }
      expect(caught, `expected error for ${tc.input}`).not.toBeNull();
      for (const bad of tc.forbid) {
        expect(caught!.message).not.toContain(bad);
      }
    }
  });

  it('round-trips Azure DevOps query escaping for special characters', () => {
    const urls = [
      'https://dev.azure.com/org/proj/_git/repo?path=/custom/c%2B%2B&version=GBmain',
      'https://dev.azure.com/org/proj/_git/repo?path=/custom/a%26b&version=GBmain',
      'https://dev.azure.com/org/proj/_git/repo?path=/custom/k%3Dv&version=GBmain',
      'https://dev.azure.com/org/proj/_git/repo?path=/custom/100%25&version=GBmain',
      'https://dev.azure.com/org/proj/_git/repo?path=/custom/c%23&version=GBmain',
      'https://dev.azure.com/org/proj/_git/repo?path=/custom/caf%C3%A9%20c%2B%2B%20%26%20co&version=GBmain&token=ADO_TOK',
      'https://dev.azure.com/org/My%20Project/_git/repo?path=/other/x',
    ];
    for (const u of urls) {
      const res = normalizeSkillURIClient(u, true);
      expect(res.canonical).toBe(u);
      expect(normalizeSkillURIClient(res.canonical, true).canonical).toBe(u);
    }
  });

  it('matches Go NormalizeSkillURIWithMultiProvider for every pkg/api fixture case', () => {
    interface SkillURIFixtureCase {
      input: string;
      multiProvider: boolean;
      canonical?: string;
      errorClass?: string;
    }
    const fixturePath = resolve(
      dirname(fileURLToPath(import.meta.url)),
      '../../../../pkg/api/testdata/skill_uri_normalize_fixture.json'
    );
    const fixture = JSON.parse(readFileSync(fixturePath, 'utf-8')) as {
      cases: SkillURIFixtureCase[];
    };
    expect(fixture.cases.length).toBeGreaterThan(0);

    for (const tc of fixture.cases) {
      const label = `${tc.input} (multiProvider=${tc.multiProvider})`;
      if (!tc.errorClass) {
        const res = normalizeSkillURIClient(tc.input, tc.multiProvider);
        expect(res.canonical, label).toBe(tc.canonical);
      } else if (tc.errorClass === 'unsupported_scheme') {
        // The client passes unknown or flag-disabled schemes through to the Hub.
        const res = normalizeSkillURIClient(tc.input, tc.multiProvider);
        expect(res, label).toEqual({ canonical: tc.input.trim(), transformed: false });
      } else if (tc.errorClass === 'nested_gitlab_delimiter') {
        expect(() => normalizeSkillURIClient(tc.input, tc.multiProvider), label).toThrow(
          "nested GitLab groups need '//' before the skill name"
        );
      } else if (tc.errorClass === 'scion_scheme') {
        expect(() => normalizeSkillURIClient(tc.input, tc.multiProvider), label).toThrow(
          'scion:// is not a supported scheme'
        );
      } else {
        expect(() => normalizeSkillURIClient(tc.input, tc.multiProvider), label).toThrow();
      }
    }
  });

  it('passes non-GitHub schemes and web URLs through untouched when multiProvider is false', () => {
    const inputs = [
      'gl://group/project/my-skill',
      'gl://a/b/c/d',
      'ado://org/proj/repo/my-skill',
      'bb://ws/repo/my-skill',
      'https://gitlab.com/group/project/-/tree/main/skills/my-skill',
      'https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=GBmain',
      'https://bitbucket.org/ws/repo/src/main/skills/my-skill',
    ];
    for (const input of inputs) {
      const res = normalizeSkillURIClient(input, false);
      expect(res.canonical).toBe(input);
      expect(res.transformed).toBe(false);
    }
  });

  it('detects provider for shorthand and web URLs via skillUriProvider', () => {
    expect(skillUriProvider('gh://org/repo/skill')).toBe('github');
    expect(skillUriProvider('gl://group/project/skill')).toBe('gitlab');
    expect(skillUriProvider('ado://org/proj/repo/skill')).toBe('azuredevops');
    expect(skillUriProvider('bb://ws/repo/skill')).toBe('bitbucket');
    expect(skillUriProvider('https://github.com/org/repo/tree/main/skills/a')).toBe('github');
    expect(skillUriProvider('https://gitlab.com/g/p/-/tree/main/skills/a')).toBe('gitlab');
    expect(skillUriProvider('https://dev.azure.com/o/p/_git/r?path=/skills/a')).toBe('azuredevops');
    expect(skillUriProvider('https://myorg.visualstudio.com/p/_git/r?path=/skills/a')).toBe(
      'azuredevops'
    );
    expect(skillUriProvider('https://bitbucket.org/w/r/src/main/skills/a')).toBe('bitbucket');
    expect(skillUriProvider('skill://scion/global/my-skill')).toBeNull();
    expect(skillUriProvider('scion-platform://git-operations')).toBeNull();
    expect(skillUriProvider('bare-skill')).toBeNull();
  });

  it('normalizes gh:// explicit subpaths, slashed refs, uppercase scheme, and skills/<name> collapse', () => {
    expect(normalizeSkillURIClient(`gh://acme/repo/.claude/skills/triage@${SHA}`, false)).toEqual({
      canonical: `gh://acme/repo/.claude/skills/triage@${SHA}`,
      transformed: false,
    });
    expect(
      normalizeSkillURIClient('gh://acme/repo/.claude/skills/triage@release/v1.2', false)
    ).toEqual({
      canonical: 'gh://acme/repo/.claude/skills/triage@release/v1.2',
      transformed: false,
    });
    expect(normalizeSkillURIClient('GH://acme/repo/.claude/skills/triage@main', false)).toEqual({
      canonical: 'gh://acme/repo/.claude/skills/triage@main',
      transformed: true,
    });
    expect(normalizeSkillURIClient('gh://acme/repo/skills/triage@main?token=TOK', false)).toEqual({
      canonical: 'gh://acme/repo/triage@main?token=TOK',
      transformed: true,
    });
    expect(normalizeSkillURIClient('gh://acme/repo/Skills/triage@main', false)).toEqual({
      canonical: 'gh://acme/repo/Skills/triage@main',
      transformed: false,
    });

    for (const invalid of [
      'gh://acme/repo/a@b/skills/triage@main',
      'gh://acme/repo/foo@bar@baz',
      'gh://acme/repo/.claude:bad/skills/triage',
      'gh://acme/repo/.claude\\skills/triage',
      'gh://acme/repo/ .claude/skills/triage',
      'gh://acme/repo/.claude/skills/triage/',
      'gh://acme/repo//triage',
      'gh://acme/repo/.claude/../secret',
      'gh://acme/repo/' + 'a/'.repeat(16) + 'triage',
      'gh://acme/repo/triage@' + 'é'.repeat(128),
    ]) {
      expect(() => normalizeSkillURIClient(invalid, false), invalid).toThrow();
    }
  });

  it('keeps skill name and slashed @ref visible in splitMiddleTruncatedUri', () => {
    expect(splitMiddleTruncatedUri('gh://owner/repo/.claude/skills/triage@release/v1.2')).toEqual({
      prefix: 'gh://owner/repo/.claude/skills/',
      name: 'triage@release/v1.2',
    });
    expect(
      splitMiddleTruncatedUri('gh://owner/repo/.claude/skills/triage@release/v1.2?token=TOK')
    ).toEqual({
      prefix: 'gh://owner/repo/.claude/skills/',
      name: 'triage@release/v1.2?token=TOK',
    });
    expect(splitMiddleTruncatedUri('gh://owner/repo/my-skill@main')).toEqual({
      prefix: 'gh://owner/repo/',
      name: 'my-skill@main',
    });
    expect(splitMiddleTruncatedUri('bare-skill')).toBeNull();
  });
});

describe('injected-skills-panel — multi-provider UI & discovery (experiment on vs off)', () => {
  beforeAll(async () => {
    await import('./injected-skills-panel.js');
  });

  afterEach(cleanup);

  it('offers directory discovery for GitLab, ADO, and Bitbucket URLs when scm.multi_provider is on', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    const el = await createPanel('project', []);

    for (const dirUrl of [
      'https://gitlab.com/group/project/-/tree/main/skills',
      'https://gitlab.com/group/sub/project/-/tree/main/custom',
      'https://dev.azure.com/org/proj/_git/repo?path=/skills&version=GBmain',
      'https://myorg.visualstudio.com/proj/_git/repo?path=/skills',
      'https://bitbucket.org/ws/repo/src/main/skills',
    ]) {
      el.dialogUri = dirUrl;
      el.dialogTransformed = null;
      expect(el.showDiscoverButton, `expected discover button for ${dirUrl}`).toBe(true);
    }

    // Single-skill shorthands do not offer discovery
    for (const singleUri of [
      'gl://group/project/my-skill@main',
      'ado://org/proj/repo/my-skill@main',
      'bb://ws/repo/my-skill@main',
    ]) {
      el.dialogUri = singleUri;
      el.dialogTransformed = null;
      expect(el.showDiscoverButton, `expected no discover button for ${singleUri}`).toBe(false);
    }

    // Non-443 port or embedded userinfo does not offer discovery
    el.dialogUri = 'https://oauth2:tok@gitlab.com/group/project/-/tree/main/skills';
    el.dialogTransformed = null;
    expect(el.showDiscoverButton).toBe(false);

    el.dialogUri = 'https://gitlab.com:8443/group/project/-/tree/main/skills';
    el.dialogTransformed = null;
    expect(el.showDiscoverButton).toBe(false);
  });

  it('hides directory discovery for GitLab, ADO, and Bitbucket URLs when scm.multi_provider is off', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, false);
    const el = await createPanel('project', []);

    for (const dirUrl of [
      'https://gitlab.com/group/project/-/tree/main/skills',
      'https://dev.azure.com/org/proj/_git/repo?path=/skills',
      'https://bitbucket.org/ws/repo/src/main/skills',
    ]) {
      el.dialogUri = dirUrl;
      el.dialogTransformed = null;
      expect(el.showDiscoverButton).toBe(false);
    }
  });

  it('posts raw GitLab/ADO/Bitbucket directory URL to discover-directory when experiment is on', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    const calls: Call[] = [];
    const glDir = 'https://gitlab.com/group/sub/project/-/tree/main/skills';
    const el = await createPanel('project', calls, {
      discover: {
        status: 200,
        body: {
          skills: [{ uri: 'gl://group/sub/project//alpha@main', name: 'alpha' }],
          count: 1,
        },
      },
    });
    await openUriDialog(el, glDir);
    await el.handleDiscoverDirectory();
    await el.updateComplete;

    const discover = calls.find((c) => c.url.includes('discover-directory'));
    expect(discover).toBeDefined();
    expect(discover!.body).toEqual({ sourceUrl: glDir, projectId: 'proj-1' });
    expect(el.discoveryDialogOpen).toBe(true);
    expect(el.discoveredSkills).toEqual([
      { uri: 'gl://group/sub/project//alpha@main', name: 'alpha' },
    ]);
  });

  it('shows provider icons on skill rows only when scm.multi_provider is on', async () => {
    const entries = [
      { id: '1', skillUri: 'gh://org/repo/a@main' },
      { id: '2', skillUri: 'gl://group/sub/proj//b@main' },
      { id: '3', skillUri: 'ado://org/proj/repo/c@main' },
      { id: '4', skillUri: 'bb://ws/repo/d@main' },
      { id: '5', skillUri: 'skill://scion/global/hub-skill' },
    ];

    // Off: no .skill-provider-icon rendered
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, false);
    const elOff = await createPanel('project', [], { entries });
    expect(elOff.shadowRoot?.querySelectorAll('.skill-provider-icon').length).toBe(0);

    // On: provider icons rendered for the 4 SCM refs, omitted for skill://
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    const elOn = await createPanel('project', [], { entries });
    const icons = [...(elOn.shadowRoot?.querySelectorAll('.skill-provider-icon') ?? [])].map((i) =>
      i.getAttribute('name')
    );
    expect(icons).toEqual(['github', 'gitlab', 'microsoft', 'bucket']);
  });

  it('renders provider prefix icon and surfaces nested GitLab // error on submit when experiment is on', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    const calls: Call[] = [];
    const el = await createPanel('project', calls);
    await openUriDialog(el, 'gl://a/b/c/d');

    const prefixIcon = el.shadowRoot?.querySelector(
      'sl-input[label="Skill URI"] sl-icon[slot="prefix"]'
    );
    expect(prefixIcon?.getAttribute('name')).toBe('gitlab');

    await el.handleAddSkill(new Event('submit'));
    await el.updateComplete;

    expect(el.dialogError).toContain("nested GitLab groups need '//' before the skill name");
    expect(calls.filter((c) => c.method === 'POST')).toHaveLength(0);

    // Editing the URI clears stale dialogError / discoveryError immediately
    el.discoveryError = 'stale discovery error';
    const input = el.shadowRoot?.querySelector('sl-input[label="Skill URI"]') as any;
    input.value = 'gl://a/b/c//d';
    input.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(el.dialogError).toBeNull();
    expect(el.discoveryError).toBeNull();
  });

  it('submits the trimmed raw URI so the Hub stays authoritative for canonicalization', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    const calls: Call[] = [];
    const el = await createPanel('project', calls);
    const rawUrl = 'https://gitlab.com/group/sub/project/-/tree/main/skills/my-skill';
    await openUriDialog(el, `  ${rawUrl}  `);

    await el.handleAddSkill(new Event('submit'));
    await el.updateComplete;

    const postCalls = calls.filter((c) => c.method === 'POST');
    expect(postCalls).toHaveLength(1);
    expect(postCalls[0].body.skillUri).toBe(rawUrl);
  });

  it.each([false, true])(
    'hub scope PUTs the canonical URI for a GitHub blob URL (scm.multi_provider=%s)',
    async (multiProvider) => {
      setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, multiProvider);
      const calls: Call[] = [];
      const el = await createPanel('hub', calls);
      await openUriDialog(el, 'https://github.com/o/r/blob/main/skills/s/SKILL.md');

      await el.handleAddSkill(new Event('submit'));
      await el.updateComplete;

      const putCalls = calls.filter((c) => c.method === 'PUT');
      expect(putCalls).toHaveLength(1);
      const uris: string[] = putCalls[0].body.user_defined.map((r: any) => r.uri);
      expect(uris).toContain('gh://o/r/s@main');
    }
  );
});
