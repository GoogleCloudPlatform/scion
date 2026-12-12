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
 * The artifact Share dialog: share links (create once-shown, revoke),
 * people and projects (grants) and retention with the warning of what an
 * expiry change cuts; and its retention mode (Retention and access,
 * ptone/scion#4535 mock states S5 and S6): retention first, links with
 * Revoke only, grants with Remove only.
 */

import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';

import { resetPrincipalNames } from '../../client/principal-names.js';
import type {
  Artifact,
  ArtifactGrant,
  ReviewRequestResult,
  ShareLink,
} from '../../client/artifacts.js';
import {
  expiryWarning,
  retentionExpiry,
  splitPrincipal,
  type ScionArtifactShareDialog,
} from './artifact-share-dialog.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import type { AccessCapabilities } from './artifact-access-sections.js';
import { formatInstant } from '../../utils/time.js';

const ID = '00000000-0000-4000-8000-000000000001';
const BASE = `/api/v1/artifacts/${ID}`;
const DAY = 24 * 60 * 60 * 1000;

function artifact(extra: Partial<Artifact> = {}): Artifact {
  return {
    id: ID,
    ref: `scion://artifact/${ID}`,
    scopeKind: 'project',
    scopeRef: 'proj-1',
    ownerKind: 'user',
    ownerRef: 'user-me',
    title: 'Q3 rollout plan',
    currentSeq: 2,
    createdAt: '2026-10-01T12:00:00Z',
    updatedAt: '2026-10-05T12:00:00Z',
    ...extra,
  };
}

function link(id: string, daysLeft: number): ShareLink {
  return {
    id,
    createdAt: new Date(Date.now() - DAY).toISOString(),
    expiresAt: new Date(Date.now() + daysLeft * DAY).toISOString(),
    createdBy: 'user:user-me',
  };
}

const HOME: ArtifactGrant = {
  id: 'g-home',
  subjectKind: 'scope',
  subjectRef: 'proj-1',
  permission: 'read',
  home: true,
  createdAt: '2026-10-01T12:00:00Z',
};
const PRIYA: ArtifactGrant = {
  id: 'g-priya',
  subjectKind: 'principal',
  subjectRef: 'user:user-priya',
  permission: 'write',
  createdAt: '2026-10-02T12:00:00Z',
};

interface Call {
  method: string;
  url: string;
  body: unknown;
}

interface Server {
  calls: Call[];
  links: ShareLink[];
  grants: ArtifactGrant[];
  cross: boolean;
  clamped: boolean;
  /** When set, POST /grants answers the 403 of a refused request. */
  refuseGrant?: boolean;
  /** When set, POST /grants answers the 409 of an artifact at its grant limit. */
  grantsFull?: boolean;
  /** The hub's link lifetimes GET /links reports; absent like an older hub. */
  lifetimes?: { defaultTtlHours: number; maxTtlHours: number };
  /** When set, link creation waits until the test calls release(). */
  holdCreate?: boolean;
  /** When set, POST /links answers this hub refusal. */
  createError?: { status: number; code: string; message: string };
  /** When set, POST /links answers with this shareUrl (a hub with a content host). */
  shareUrl?: string;
  /** When set, POST /review-requests returns these per-reviewer results. */
  reviewRequestResults?: ReviewRequestResult[];
  /** When set, POST /review-requests answers this HTTP error. */
  reviewRequestError?: { status: number; code: string; message: string };
  /** When set, POST /review-requests waits until the test calls releaseReviewRequest(). */
  holdReviewRequest?: boolean;
  releaseReviewRequest?: () => void;
  /** Optional custom users list returned by GET /api/v1/users?search=. */
  users?: Array<{ id: string; email: string; displayName?: string; status?: string }>;
  release?: () => void;
}

function json(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function mockServer(init: Partial<Server> = {}): Server {
  const s: Server = {
    calls: [],
    links: [],
    grants: [HOME],
    cross: false,
    clamped: false,
    ...init,
  };
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, opts?: RequestInit) => {
      const url = requestUrl(input);
      const method = opts?.method ?? 'GET';
      const body = typeof opts?.body === 'string' ? JSON.parse(opts.body) : undefined;
      s.calls.push({ method, url, body });
      if (url === `${BASE}/links` && method === 'GET')
        return json({ links: s.links, ...s.lifetimes });
      if (url === `${BASE}/links` && method === 'POST') {
        if (s.createError) {
          const { status, code, message } = s.createError;
          return json({ error: { code, message } }, status);
        }
        const l = link('l-new', (body as { ttlHours: number }).ttlHours / 24);
        const answer = (): Promise<Response> =>
          json(
            {
              link: l,
              url: '/api/v1/artifacts/shared/TOKEN123',
              ...(s.shareUrl ? { shareUrl: s.shareUrl } : {}),
              clampedToArtifactExpiry: s.clamped,
            },
            201
          );
        if (s.holdCreate) {
          return new Promise<Response>((resolve) => {
            s.release = (): void => void answer().then(resolve);
          });
        }
        return answer();
      }
      if (url.startsWith(`${BASE}/links/`) && url.endsWith('/reveal') && method === 'POST') {
        const lid = url.slice(`${BASE}/links/`.length, -'/reveal'.length);
        const found = s.links.find((l) => l.id === lid) ?? link(lid, 7);
        return json({
          link: found,
          url: `/api/v1/artifacts/shared/REVEALED-${lid}`,
          ...(s.shareUrl ? { shareUrl: s.shareUrl } : {}),
        });
      }
      if (url.startsWith(`${BASE}/links/`) && url.endsWith('/extend') && method === 'POST') {
        const lid = url.slice(`${BASE}/links/`.length, -'/extend'.length);
        const found = s.links.find((l) => l.id === lid) ?? link(lid, 7);
        const ttlHours = (body as { ttlHours: number }).ttlHours;
        const nextExp = new Date(Date.now() + ttlHours * 3600 * 1000).toISOString();
        const updated: ShareLink = { ...found, expiresAt: nextExp };
        s.links = s.links.map((l) => (l.id === lid ? updated : l));
        return json({
          link: updated,
          previousExpiresAt: found.expiresAt,
          clampedToArtifactExpiry: s.clamped,
        });
      }
      if (url.startsWith(`${BASE}/links/`) && method === 'DELETE') {
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (url === `${BASE}/grants` && method === 'GET') {
        return json({ grants: s.grants, crossProjectSharing: s.cross });
      }
      if (url === `${BASE}/grants` && method === 'POST') {
        if (s.grantsFull) {
          return json(
            {
              error: {
                code: 'too_many_grants',
                message: 'the artifact already has 100 grants; remove one first',
              },
            },
            409
          );
        }
        if (s.refuseGrant) {
          return json(
            {
              error: { code: 'forbidden', message: 'You can view this artifact but not share it' },
            },
            403
          );
        }
        const b = body as Pick<ArtifactGrant, 'subjectKind' | 'subjectRef' | 'permission'>;
        const existing = s.grants.find((g) => g.subjectRef === b.subjectRef);
        return json(
          { grant: { id: existing?.id ?? 'g-new', createdAt: '2026-10-08T12:00:00Z', ...b } },
          existing ? 200 : 201
        );
      }
      if (url.startsWith(`${BASE}/grants/`) && method === 'DELETE') {
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (url === BASE && method === 'PATCH') {
        const b = body as { expiresAt: string | null };
        return json({ artifact: artifact(b.expiresAt ? { expiresAt: b.expiresAt } : {}) });
      }
      if (url === `${BASE}/review-requests` && method === 'POST') {
        const answer = (): Promise<Response> => {
          if (s.reviewRequestError) {
            const { status, code, message } = s.reviewRequestError;
            return json({ error: { code, message } }, status);
          }
          const b = body as { reviewers: string[] };
          const requests: ReviewRequestResult[] =
            s.reviewRequestResults ??
            b.reviewers.map((reviewer) => ({
              reviewer,
              outcome: 'created' as const,
              notified: true,
            }));
          return json({ requests }, 200);
        };
        if (s.holdReviewRequest) {
          return new Promise<Response>((resolve) => {
            s.releaseReviewRequest = (): void => void answer().then(resolve);
          });
        }
        return answer();
      }
      if (url.startsWith('/api/v1/users?search=')) {
        return json({
          users: s.users ?? [
            { id: 'user-alex', email: 'alex@example.com', displayName: 'Alex Reviewer' },
            { id: 'user-priya', email: 'priya@example.com', displayName: 'Priya Shah' },
          ],
        });
      }
      if (url.startsWith('/api/v1/projects?search=')) {
        return json({ projects: [{ id: 'proj-2', name: 'platform' }] });
      }
      if (url === '/api/v1/users/user-priya') return json({ displayName: 'Priya Shah' });
      if (url === '/api/v1/projects/proj-1') return json({ name: 'web-frontend' });
      if (url === '/api/v1/projects/proj-2') return json({ name: 'platform' });
      if (url === '/api/v1/agents/agent-1') return json({ name: 'report-bot' });
      return json({ error: { code: 'not_found', message: 'not found' } }, 404);
    })
  );
  return s;
}

/** The values of a select's options, in order. */
function optionValues(select: Element): Array<string | null> {
  return Array.from(select.querySelectorAll('sl-option')).map((o) => o.getAttribute('value'));
}

async function settle(el: ScionArtifactShareDialog): Promise<void> {
  for (let i = 0; i < 20; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
  }
}

async function mount(
  a: Artifact = artifact(),
  mode: 'share' | 'retention' = 'share'
): Promise<ScionArtifactShareDialog> {
  const el = document.createElement('scion-artifact-share-dialog') as ScionArtifactShareDialog;
  el.artifact = a;
  el.currentUserId = 'user-me';
  el.mode = mode;
  document.body.appendChild(el);
  el.open = true;
  await settle(el);
  return el;
}

function $(el: ScionArtifactShareDialog, sel: string): HTMLElement | null {
  return el.shadowRoot!.querySelector(sel);
}

function $$(el: ScionArtifactShareDialog, sel: string): HTMLElement[] {
  return Array.from(el.shadowRoot!.querySelectorAll(sel));
}

function button(el: ScionArtifactShareDialog, text: string, root?: HTMLElement): HTMLElement {
  const b = Array.from((root ?? el.shadowRoot!).querySelectorAll('sl-button')).find(
    (x) => x.textContent!.trim() === text
  );
  if (!b) throw new Error(`no button ${text}`);
  return b as HTMLElement;
}

/** Whether the token appears anywhere in the dialog: markup or a field's value. */
function showsToken(el: ScionArtifactShareDialog): boolean {
  const inputs = Array.from(el.shadowRoot!.querySelectorAll('sl-input')) as Array<
    HTMLElement & { value: string | null | undefined }
  >;
  return (
    el.shadowRoot!.innerHTML.includes('TOKEN123') ||
    inputs.some((i) => String(i.value ?? '').includes('TOKEN123'))
  );
}

function choose(sel: HTMLElement, value: string): void {
  (sel as HTMLElement & { value: string }).value = value;
  sel.dispatchEvent(new Event('sl-change'));
}

describe('share dialog helpers', () => {
  it('turns a retention choice into an expiry', () => {
    const now = new Date('2026-10-08T12:00:00Z');
    expect(retentionExpiry('never', '2026-12-01T00:00:00Z', now)).toBeNull();
    expect(retentionExpiry('current', '2026-12-01T00:00:00Z', now)!.toISOString()).toBe(
      '2026-12-01T00:00:00.000Z'
    );
    expect(retentionExpiry('current', undefined, now)).toBeNull();
    expect(retentionExpiry('7d', undefined, now)!.toISOString()).toBe('2026-10-15T12:00:00.000Z');
  });

  it('words what an expiry change cuts', () => {
    expect(expiryWarning(0, 0)).toBe('');
    expect(expiryWarning(1, 0)).toBe('1 link will be cut short');
    expect(expiryWarning(2, 1)).toBe('2 links will be cut short and 1 grant will be removed');
    expect(expiryWarning(0, 3)).toBe('3 grants will be removed');
  });

  it('splits principal references', () => {
    expect(splitPrincipal('user:u-1')).toEqual(['user', 'u-1']);
    expect(splitPrincipal('agent:a-1')).toEqual(['agent', 'a-1']);
    expect(splitPrincipal('proj-1')).toEqual(['', '']);
    expect(splitPrincipal('group:g')).toEqual(['', '']);
  });
});

describe('share dialog', () => {
  beforeAll(async () => {
    await import('./artifact-share-dialog.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.useRealTimers();
    resetPrincipalNames();
  });

  it('lists links and grants; the home project cannot be removed', async () => {
    mockServer({ links: [link('l-1', 7), link('l-2', 2)], grants: [HOME, PRIYA] });
    const el = await mount();
    expect($$(el, 'tbody tr')).toHaveLength(2);
    expect($$(el, 'tbody tr')[1].textContent).toContain('(in 2 days)');
    expect($$(el, 'tbody tr')[0].textContent).toContain('You');

    const grants = $$(el, '.grant');
    expect(grants).toHaveLength(2);
    expect(grants[0].textContent).toContain('web-frontend');
    expect(grants[0].textContent).toContain('(home project)');
    expect(grants[0].querySelector('sl-button')).toBeNull();
    expect(grants[1].textContent).toContain('Priya Shah');
    expect((grants[1].querySelector('sl-select') as HTMLElement & { value: string }).value).toBe(
      'write'
    );
    expect(button(el, 'Remove', grants[1])).not.toBeNull();
    // Cross-project sharing is off: said once, and projects are not offered.
    expect(el.shadowRoot!.textContent).toContain(
      'Sharing with other projects is turned off on this hub.'
    );
  });

  it('shows a review grant with its label only and offers review in no menu', async () => {
    const REVIEWER: ArtifactGrant = {
      id: 'g-review',
      subjectKind: 'principal',
      subjectRef: 'user:user-alex',
      permission: 'review',
      createdAt: '2026-10-03T12:00:00Z',
    };
    mockServer({ grants: [HOME, PRIYA, REVIEWER] });
    const el = await mount();
    const grants = $$(el, '.grant');
    expect(grants).toHaveLength(3);
    expect(grants[2].textContent).toContain('Can review');
    expect(grants[2].querySelector('sl-select')).toBeNull();
    expect(button(el, 'Remove', grants[2])).not.toBeNull();
    const menus = $$(el, 'sl-select[aria-label="Permission"]');
    expect(menus).toHaveLength(3); // the Add row, the home grant and Priya's grant
    for (const select of menus) {
      const values = Array.from(select.querySelectorAll('sl-option')).map((o) =>
        o.getAttribute('value')
      );
      // The home grant offers read or write (ptone/scion#4582); the rest add admin.
      const isHome = grants[0].contains(select);
      expect(values).toEqual(isHome ? ['read', 'write'] : ['read', 'write', 'admin']);
    }
  });

  it('shows the empty state with no links', async () => {
    mockServer();
    const el = await mount();
    expect($(el, 'table')).toBeNull();
    expect(el.shadowRoot!.textContent).toContain('No active links.');
  });

  it('offers the hub link lifetimes up to its maximum and preselects its default (ptone/scion#4585)', async () => {
    const s = mockServer({ lifetimes: { defaultTtlHours: 48, maxTtlHours: 240 } });
    const el = await mount();
    const ttl = $(el, '#ttl') as HTMLElement & { value: string };
    expect(optionValues(ttl)).toEqual(['24', '48', '168', '240']);
    expect(ttl.value).toBe('48');
    button(el, 'Create link').click();
    await settle(el);
    const post = s.calls.find((c) => c.method === 'POST' && c.url === `${BASE}/links`)!;
    expect(post.body).toEqual({ ttlHours: 48 });
  });

  it('keeps the preset link lifetimes when the hub does not report its own', async () => {
    mockServer();
    const el = await mount();
    const ttl = $(el, '#ttl') as HTMLElement & { value: string };
    expect(optionValues(ttl)).toEqual(['24', '168', '720']);
    expect(ttl.value).toBe('168');
  });

  it('creates a link with the chosen lifetime and shows it only once', async () => {
    const s = mockServer();
    const el = await mount();
    choose($(el, '#ttl')!, '24');
    button(el, 'Create link').click();
    await settle(el);
    const post = s.calls.find((c) => c.method === 'POST' && c.url === `${BASE}/links`)!;
    expect(post.body).toEqual({ ttlHours: 24 });

    const input = $(el, '.created sl-input') as HTMLElement & { value: string };
    expect(input.value).toBe(`${window.location.origin}/api/v1/artifacts/shared/TOKEN123`);
    const once = $(el, '.created .once')!.textContent!.replace(/\s+/g, ' ').trim();
    expect(once).toMatch(
      /^Copy it now: the link is shown only once\. Anyone with it can view this artifact until .+ or until you revoke it\.$/
    );
    expect($(el, '.clamped')).toBeNull();
    expect($$(el, 'tbody tr')).toHaveLength(1);

    // Closing forgets the link at once, before any reopening.
    el.open = false;
    await settle(el);
    expect($(el, '.created')).toBeNull();
    expect(showsToken(el)).toBe(false);
    el.open = true;
    await settle(el);
    expect($(el, '.created')).toBeNull();
    expect(showsToken(el)).toBe(false);
  });

  it('shows and copies the hub shareUrl when the hub has a content host (ptone/scion#7107)', async () => {
    const shareUrl = 'https://links.example.net/api/v1/artifacts/shared/TOKEN123';
    mockServer({ shareUrl });
    const writeText = vi.fn(() => Promise.resolve());
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    const el = await mount();
    button(el, 'Create link').click();
    await settle(el);

    const input = $(el, '.created sl-input') as HTMLElement & { value: string };
    expect(input.value).toBe(shareUrl);
    button(el, 'Copy').click();
    await settle(el);
    expect(writeText).toHaveBeenCalledWith(shareUrl);
  });

  it('keeps its own copy-failure message, without throwing, when the clipboard is unavailable (ptone/scion#7555)', async () => {
    mockServer();
    const original = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
    try {
      const el = await mount();
      button(el, 'Create link').click();
      await settle(el);
      button(el, 'Copy').click();
      await settle(el);
      expect($(el, 'sl-alert[variant="danger"]')!.textContent).toContain(
        'Could not copy. Select the link and copy it yourself.'
      );
    } finally {
      if (original) Object.defineProperty(navigator, 'clipboard', original);
      else delete (navigator as unknown as Record<string, unknown>).clipboard;
    }
  });

  it('forgets a created link when Done closes the dialog', async () => {
    mockServer();
    const el = await mount();
    const closed: Event[] = [];
    el.addEventListener('artifact-share-closed', (e) => closed.push(e));
    button(el, 'Create link').click();
    await settle(el);
    expect(showsToken(el)).toBe(true);
    button(el, 'Done').click();
    await settle(el);
    expect(closed).toHaveLength(1);
    // The parent has not set open=false yet; the link is already gone.
    expect(el.open).toBe(true);
    expect(showsToken(el)).toBe(false);
  });

  for (const how of ['closed', 'closed and reopened', 'removed'] as const) {
    it(`never shows a link whose creation answers after the dialog was ${how}`, async () => {
      const s = mockServer({ holdCreate: true });
      const el = await mount();
      button(el, 'Create link').click();
      await settle(el);
      expect(s.release).toBeDefined();
      if (how === 'removed') {
        el.remove();
      } else {
        el.open = false;
        await settle(el);
        if (how === 'closed and reopened') {
          el.open = true;
          await settle(el);
        }
      }
      s.release!();
      await settle(el);
      expect(showsToken(el)).toBe(false);
      expect((el as unknown as { created: unknown }).created).toBeNull();
    });
  }

  it('says when a link is cut to the artifact’s expiry', async () => {
    mockServer({ clamped: true });
    const el = await mount(artifact({ expiresAt: new Date(Date.now() + 2 * DAY).toISOString() }));
    expect(el.shadowRoot!.textContent).toContain('This artifact expires');
    button(el, 'Create link').click();
    await settle(el);
    // As in the approved mock (state 1d): the success alert keeps only the
    // shown-once line, and a separate notice gives the link's end.
    const once = $(el, '.created .once')!.textContent!.replace(/\s+/g, ' ').trim();
    expect(once).toBe('Copy it now: the link is shown only once.');
    expect($(el, '.created')!.textContent).not.toContain('when the artifact expires');
    const clamped = $(el, 'sl-alert.clamped')!;
    expect(clamped.getAttribute('variant')).toBe('primary');
    expect(clamped.textContent!.replace(/\s+/g, ' ').trim()).toMatch(
      /^The link ends .+, when the artifact expires\.$/
    );
    expect(clamped.querySelector('strong')!.textContent).not.toBe('');
  });

  it('revokes a link', async () => {
    const s = mockServer({ links: [link('l-1', 7)] });
    const el = await mount();
    button(el, 'Revoke').click();
    await settle(el);
    expect(s.calls.some((c) => c.method === 'DELETE' && c.url === `${BASE}/links/l-1`)).toBe(true);
    expect(el.shadowRoot!.textContent).toContain('No active links.');
  });

  it('shares with a user found by search, skipping who already has access', async () => {
    const s = mockServer({ grants: [HOME, PRIYA] });
    const el = await mount();
    vi.useFakeTimers();
    const input = $(el, '.picker sl-input') as HTMLElement & { value: string };
    input.value = 're';
    input.dispatchEvent(new Event('sl-input'));
    await vi.advanceTimersByTimeAsync(300);
    vi.useRealTimers();
    await settle(el);
    expect(s.calls.some((c) => c.url.startsWith('/api/v1/projects?search='))).toBe(false);
    const options = $$(el, '.suggestions button');
    expect(options.map((o) => o.textContent!.replace(/\s+/g, ' ').trim())).toEqual([
      'Alex Reviewer alex@example.com',
    ]);
    options[0].click();
    await settle(el);
    choose($(el, 'section[aria-labelledby="people-heading"] .row sl-select')!, 'read');
    button(el, 'Add').click();
    await settle(el);
    const post = s.calls.find((c) => c.method === 'POST' && c.url === `${BASE}/grants`)!;
    expect(post.body).toEqual({
      subjectKind: 'principal',
      subjectRef: 'user:user-alex',
      permission: 'read',
    });
    expect($$(el, '.grant').map((g) => g.textContent)).toEqual(
      expect.arrayContaining([expect.stringContaining('Alex Reviewer')])
    );
  });

  it('offers projects when cross-project sharing is on, and notes it on project rows', async () => {
    const platform: ArtifactGrant = {
      id: 'g-platform',
      subjectKind: 'scope',
      subjectRef: 'proj-2',
      permission: 'read',
      createdAt: '2026-10-03T12:00:00Z',
    };
    const s = mockServer({ cross: true, grants: [HOME, platform] });
    const el = await mount();
    const row = $$(el, '.grant')[1];
    expect(row.textContent).toContain('platform');
    expect(row.textContent).toContain('Cross-project sharing is on for this hub');
    expect(el.shadowRoot!.textContent).not.toContain('turned off');

    vi.useFakeTimers();
    const input = $(el, '.picker sl-input') as HTMLElement & { value: string };
    input.value = 'plat';
    input.dispatchEvent(new Event('sl-input'));
    await vi.advanceTimersByTimeAsync(300);
    vi.useRealTimers();
    await settle(el);
    expect(s.calls.some((c) => c.url.startsWith('/api/v1/projects?search=plat'))).toBe(true);
    // platform already has a grant, so only users are offered.
    expect($$(el, '.suggestions button').some((b) => b.textContent!.includes('platform'))).toBe(
      false
    );
  });

  it('changes and removes a grant', async () => {
    const s = mockServer({ grants: [HOME, PRIYA] });
    const el = await mount();
    choose($$(el, '.grant')[1].querySelector('sl-select')!, 'admin');
    await settle(el);
    const post = s.calls.find((c) => c.method === 'POST' && c.url === `${BASE}/grants`)!;
    expect(post.body).toEqual({
      subjectKind: 'principal',
      subjectRef: 'user:user-priya',
      permission: 'admin',
    });
    button(el, 'Remove', $$(el, '.grant')[1]).click();
    await settle(el);
    expect(s.calls.some((c) => c.method === 'DELETE' && c.url === `${BASE}/grants/g-priya`)).toBe(
      true
    );
    expect($$(el, '.grant')).toHaveLength(1);
  });

  it('offers read or write, never admin, on the home project grant, and raises it to write', async () => {
    const s = mockServer({ grants: [HOME, PRIYA] });
    const el = await mount();
    const home = $$(el, '.grant')[0];
    const select = home.querySelector('sl-select') as (HTMLElement & { value: string }) | null;
    expect(select).not.toBeNull();
    expect(select!.value).toBe('read');
    expect(
      Array.from(select!.querySelectorAll('sl-option')).map((o) => o.getAttribute('value'))
    ).toEqual(['read', 'write']);
    expect(home.querySelector('sl-button')).toBeNull();
    choose(select!, 'write');
    await settle(el);
    const post = s.calls.find((c) => c.method === 'POST' && c.url === `${BASE}/grants`)!;
    expect(post.body).toEqual({ subjectKind: 'scope', subjectRef: 'proj-1', permission: 'write' });
  });

  it('locks a grant to another project while cross-project sharing is off, keeping Remove', async () => {
    const platform: ArtifactGrant = {
      id: 'g-platform',
      subjectKind: 'scope',
      subjectRef: 'proj-2',
      permission: 'read',
      createdAt: '2026-10-03T12:00:00Z',
    };
    const s = mockServer({ cross: false, grants: [HOME, platform] });
    const el = await mount();
    const row = $$(el, '.grant')[1];
    expect(row.querySelector('sl-select')!.hasAttribute('disabled')).toBe(true);
    expect(row.textContent).toContain(
      'Cross-project sharing is off: this grant can be removed but not changed'
    );
    const remove = button(el, 'Remove', row);
    expect(remove.hasAttribute('disabled')).toBe(false);
    remove.click();
    await settle(el);
    expect(
      s.calls.some((c) => c.method === 'DELETE' && c.url === `${BASE}/grants/g-platform`)
    ).toBe(true);
  });

  it('lets a grant to another project change while cross-project sharing is on', async () => {
    const platform: ArtifactGrant = {
      id: 'g-platform',
      subjectKind: 'scope',
      subjectRef: 'proj-2',
      permission: 'read',
      createdAt: '2026-10-03T12:00:00Z',
    };
    mockServer({ cross: true, grants: [HOME, platform] });
    const el = await mount();
    const row = $$(el, '.grant')[1];
    expect(row.querySelector('sl-select')!.hasAttribute('disabled')).toBe(false);
    expect(row.textContent).not.toContain('can be removed but not changed');
  });

  it('warns what a shorter expiry cuts and saves it', async () => {
    const s = mockServer({ links: [link('l-1', 7), link('l-2', 2)], grants: [HOME, PRIYA] });
    const el = await mount();
    const changed: Artifact[] = [];
    el.addEventListener('artifact-changed', (e) =>
      changed.push((e as CustomEvent<Artifact>).detail)
    );
    expect(button(el, 'Done')).not.toBeNull();

    choose($(el, '#retention')!, '1d');
    await settle(el);
    expect(el.shadowRoot!.textContent).toContain('was: Never');
    expect($(el, 'sl-alert[variant="warning"]')!.textContent).toContain(
      '2 links will be cut short and 2 grants will be removed'
    );
    button(el, 'Save').click();
    await settle(el);
    const patch = s.calls.find((c) => c.method === 'PATCH')!;
    const at = new Date((patch.body as { expiresAt: string }).expiresAt).getTime();
    expect(Math.abs(at - (Date.now() + DAY))).toBeLessThan(60_000);
    expect(changed).toHaveLength(1);
    expect(changed[0].expiresAt).toBeDefined();
    expect(button(el, 'Done')).not.toBeNull();
  });

  it('clears an expiry, and Cancel drops an unsaved change', async () => {
    const s = mockServer();
    const el = await mount(artifact({ expiresAt: new Date(Date.now() + 5 * DAY).toISOString() }));
    choose($(el, '#retention')!, '30d');
    await settle(el);
    button(el, 'Cancel').click();
    await settle(el);
    expect(($(el, '#retention') as HTMLElement & { value: string }).value).toBe('current');
    expect(s.calls.some((c) => c.method === 'PATCH')).toBe(false);

    choose($(el, '#retention')!, 'never');
    await settle(el);
    expect($(el, 'sl-alert[variant="warning"]')).toBeNull();
    button(el, 'Save').click();
    await settle(el);
    expect(s.calls.find((c) => c.method === 'PATCH')!.body).toEqual({ expiresAt: null });
  });
});

describe('share dialog, retention mode (Retention and access)', () => {
  beforeAll(async () => {
    await import('./artifact-share-dialog.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    resetPrincipalNames();
  });

  const RESEARCH: ArtifactGrant = {
    id: 'g-research',
    subjectKind: 'scope',
    subjectRef: 'proj-2',
    permission: 'read',
    createdAt: '2026-10-03T12:00:00Z',
  };

  it('S5: retention first, links with Revoke only, grants with Remove only (no steward clause)', async () => {
    mockServer({ links: [link('l-1', 3), link('l-2', 60)], grants: [HOME, PRIYA, RESEARCH] });
    const el = await mount(artifact(), 'retention');
    expect($(el, 'sl-dialog')!.getAttribute('label')).toBe(
      'Retention and access: “Q3 rollout plan”'
    );
    const headings = $$(el, 'h3').map((h) => h.textContent!.trim());
    expect(headings).toEqual(['Retention', 'Share links', 'People and projects']);
    expect(el.shadowRoot!.textContent).toContain(
      'You can revoke links. Only the owner can create them.'
    );
    expect(el.shadowRoot!.textContent).toContain(
      'You can remove access. Only the owner can give it.'
    );
    // No way to create links or give access.
    expect($(el, '#ttl')).toBeNull();
    expect(() => button(el, 'Create link')).toThrow();
    expect(() => button(el, 'Add')).toThrow();
    expect($(el, '.picker')).toBeNull();
    // Permissions are text, never a select.
    expect($$(el, '.grant sl-select')).toHaveLength(0);
    expect($$(el, 'sl-button').filter((b) => b.textContent!.trim() === 'Revoke')).toHaveLength(2);
    const grants = $$(el, '.grant');
    expect(grants).toHaveLength(3);
    // The home project's grant is shown but never removable.
    expect(grants[0]!.textContent).toContain('(home project)');
    expect(grants[0]!.textContent).toContain('Can view');
    expect(grants[0]!.querySelector('sl-button')).toBeNull();
    expect(grants[1]!.textContent).toContain('Can edit');
    expect(grants[1]!.querySelector('sl-button')!.textContent!.trim()).toBe('Remove');
    expect(grants[2]!.querySelector('sl-button')!.textContent!.trim()).toBe('Remove');
    expect(button(el, 'Done')).toBeTruthy();
  });

  it('S5: a steward is told to create links and give access with the CLI, not that only the owner can', async () => {
    mockServer({ links: [link('l-1', 3)], grants: [HOME, PRIYA] });
    const el = document.createElement('scion-artifact-share-dialog') as ScionArtifactShareDialog;
    el.artifact = artifact();
    el.currentUserId = 'user-me';
    el.mode = 'retention';
    el.shareAuthority = 'project_owner';
    document.body.appendChild(el);
    el.open = true;
    await settle(el);
    const text = el.shadowRoot!.textContent!.replace(/\s+/g, ' ');
    expect(text).toContain('You can revoke links here. Create links with scion artifact share.');
    expect(text).toContain('You can remove access here. Give access with scion artifact grants.');
    expect(text).not.toContain('Only the owner');
    // Still no way to create links or give access in the dialog itself.
    expect($(el, '#ttl')).toBeNull();
    expect($(el, '.picker')).toBeNull();
  });

  it('S5: Revoke and Remove act at once', async () => {
    const s = mockServer({ links: [link('l-1', 3)], grants: [HOME, PRIYA] });
    const el = await mount(artifact(), 'retention');
    button(el, 'Revoke').click();
    await settle(el);
    button(el, 'Remove').click();
    await settle(el);
    expect(s.calls.filter((c) => c.method === 'DELETE').map((c) => c.url)).toEqual([
      `${BASE}/links/l-1`,
      `${BASE}/grants/g-priya`,
    ]);
    expect(el.shadowRoot!.textContent).toContain('No active links.');
    expect(el.shadowRoot!.textContent).toContain('No other people or projects have access.');
  });

  it('S5: a changed expiry warns what it cuts and saves with PATCH', async () => {
    const s = mockServer({ links: [link('l-1', 60)], grants: [HOME, PRIYA] });
    const el = await mount(artifact(), 'retention');
    choose($(el, '#retention')!, '30d');
    await settle(el);
    expect(el.shadowRoot!.textContent).toContain('was: Never');
    expect($(el, 'sl-alert[variant="warning"]')!.textContent).toContain(
      '1 link will be cut short and 2 grants will be removed'
    );
    expect(button(el, 'Cancel')).toBeTruthy();
    button(el, 'Save').click();
    await settle(el);
    const patch = s.calls.find((c) => c.method === 'PATCH')!;
    expect(patch.url).toBe(BASE);
    expect(typeof (patch.body as { expiresAt: string }).expiresAt).toBe('string');
    expect(button(el, 'Done')).toBeTruthy();
  });

  it('S6: no links, only the home grant, no expiry', async () => {
    mockServer({ links: [], grants: [HOME] });
    const el = await mount(artifact(), 'retention');
    expect(el.shadowRoot!.textContent).toContain('No active links.');
    expect(el.shadowRoot!.textContent).toContain('No other people or projects have access.');
    expect($$(el, '.grant')).toHaveLength(1);
    const sel = $(el, '#retention') as HTMLElement & { value: string };
    expect(sel.value).toBe('never');
    expect(button(el, 'Done')).toBeTruthy();
  });

  it('shows the hub refusal and keeps the dialog open', async () => {
    mockServer({ links: [], grants: [HOME, PRIYA] });
    const el = await mount(artifact(), 'retention');
    // A refused remove: the hub answers 403.
    vi.mocked(fetch).mockImplementation((input) =>
      requestUrl(input as RequestInfo).includes('/grants/')
        ? Promise.resolve(
            new Response(
              JSON.stringify({ error: { code: 'forbidden', message: 'no longer allowed' } }),
              {
                status: 403,
              }
            )
          )
        : Promise.resolve(new Response('{}'))
    );
    button(el, 'Remove').click();
    await settle(el);
    expect($(el, 'sl-alert[variant="danger"]')!.textContent).toContain('no longer allowed');
    expect(el.open).toBe(true);
  });
});

describe('share dialog, manage mode (Manage access, ptone/scion#7107)', () => {
  beforeAll(async () => {
    await import('./artifact-share-dialog.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.useRealTimers();
    resetPrincipalNames();
  });

  const caps = (c: Partial<AccessCapabilities>): AccessCapabilities => ({
    canManage: false,
    canShare: false,
    shareAuthority: '',
    ...c,
  });
  const MANAGER = caps({ canManage: true, canShare: true });
  const STEWARD_OWNER = caps({ canShare: true, shareAuthority: 'project_owner' });
  const STEWARD_DELEGATOR = caps({ canShare: true, shareAuthority: 'delegator' });

  const agentOwned = (extra: Partial<Artifact> = {}): Artifact =>
    artifact({ ownerKind: 'agent', ownerRef: 'agent-1', ...extra });

  async function mountManage(
    capabilities: AccessCapabilities | null,
    a: Artifact = agentOwned()
  ): Promise<ScionArtifactShareDialog> {
    const el = document.createElement('scion-artifact-share-dialog') as ScionArtifactShareDialog;
    el.artifact = a;
    el.currentUserId = 'user-me';
    el.mode = 'manage';
    el.capabilities = capabilities;
    document.body.appendChild(el);
    el.open = true;
    await settle(el);
    return el;
  }

  async function searchFor(el: ScionArtifactShareDialog, q: string): Promise<void> {
    vi.useFakeTimers();
    const input = $(el, '.picker sl-input') as HTMLElement & { value: string };
    input.value = q;
    input.dispatchEvent(new Event('sl-input'));
    await vi.advanceTimersByTimeAsync(300);
    vi.useRealTimers();
    await settle(el);
  }

  const text = (el: ScionArtifactShareDialog): string =>
    el.shadowRoot!.textContent!.replace(/\s+/g, ' ');
  const headings = (el: ScionArtifactShareDialog): string[] =>
    $$(el, 'h3').map((h) => h.textContent!.trim());
  const accessGets = (s: Server): string[] =>
    s.calls
      .filter(
        (c) => c.method === 'GET' && (c.url === `${BASE}/links` || c.url === `${BASE}/grants`)
      )
      .map((c) => c.url);

  it('R1/R2 manager: every section editable, all 4 levels offered (default Can view), Create link present', async () => {
    const s = mockServer({ links: [link('l-1', 7), link('l-2', 2)], grants: [HOME, PRIYA] });
    const el = await mountManage(MANAGER, artifact());
    expect($(el, 'sl-dialog')!.getAttribute('label')).toBe('Manage access: “Q3 rollout plan”');
    expect(headings(el)).toEqual(['People and access', 'Link sharing', 'Retention']);
    expect($(el, '.authority')).toBeNull();
    expect(button(el, 'Create link')).toBeTruthy();
    expect($(el, '#ttl')).not.toBeNull();
    // The full people section: Add row defaults to Can view and offers all 4 levels.
    const addSelect = $(el, '.row sl-select[aria-label="Permission"]') as HTMLElement & {
      value: string;
    };
    expect(addSelect.value).toBe('read');
    expect(optionValues(addSelect)).toEqual(['read', 'review', 'write', 'admin']);
    expect($$(el, '.grant sl-select').length).toBeGreaterThan(0);
    expect($(el, '#retention')).not.toBeNull();
    expect(text(el)).toContain(
      'Anyone with the link can view the current version without signing in. Links always expire.'
    );
    expect(text(el)).toContain('2 active links; the latest expires');
    expect(accessGets(s).sort()).toEqual([`${BASE}/grants`, `${BASE}/links`]);
    expect(button(el, 'Done')).toBeTruthy();
  });

  it('R3 steward (project owner): clause note, permission selector without Can manage (default Can view), editable grants, Create link', async () => {
    mockServer({ links: [link('l-1', 7)], grants: [HOME, PRIYA] });
    const el = await mountManage(STEWARD_OWNER);
    expect(headings(el)).toEqual(['People and access', 'Link sharing', 'Retention']);
    expect($(el, '.authority')!.textContent!.replace(/\s+/g, ' ').trim()).toBe(
      "You can manage access because you are an owner of web-frontend, the home project of this agent's artifact. You cannot give Can manage or move it."
    );
    expect(text(el)).not.toContain('scion artifact grants');
    // Add row: permission selector defaults to Can view and offers read, review, write (never admin).
    const addSelect = $(el, '.row sl-select[aria-label="Permission"]') as HTMLElement & {
      value: string;
    };
    expect(addSelect).not.toBeNull();
    expect(addSelect.value).toBe('read');
    expect(optionValues(addSelect)).toEqual(['read', 'review', 'write']);
    // The grant list: home grant editable (read/write) and not removable; user grant editable without admin and removable.
    const grants = $$(el, '.grant');
    expect(grants).toHaveLength(2);
    expect(grants[0]!.textContent).toContain('(home project)');
    expect(grants[0]!.querySelector('sl-button')).toBeNull();
    expect(optionValues(grants[0]!.querySelector('sl-select')!)).toEqual(['read', 'write']);
    expect(optionValues(grants[1]!.querySelector('sl-select')!)).toEqual([
      'read',
      'review',
      'write',
    ]);
    expect(grants[1]!.querySelector('sl-button')!.textContent!.trim()).toBe('Remove');
    // Links (phase 2): the lifetime picker, Create link and Revoke, with no
    // CLI hint for links.
    expect(button(el, 'Create link')).toBeTruthy();
    expect($(el, '#ttl')).not.toBeNull();
    expect(button(el, 'Revoke')).toBeTruthy();
    expect(text(el)).not.toContain('Create links with scion artifact share');
    expect(text(el)).not.toContain('Only the owner can create them');
    expect(text(el)).toContain('1 active link; the latest expires');
    // Retention editable.
    expect($(el, '#retention')).not.toBeNull();
  });

  it('steward sees an existing Can manage grant as read-only text (removable) and never sees admin in any menu', async () => {
    const ADMIN_GRANTEE: ArtifactGrant = {
      id: 'g-admin',
      subjectKind: 'principal',
      subjectRef: 'user:user-priya',
      permission: 'admin',
      createdAt: '2026-10-02T12:00:00Z',
    };
    mockServer({ grants: [HOME, ADMIN_GRANTEE] });
    const el = await mountManage(STEWARD_DELEGATOR);
    const grants = $$(el, '.grant');
    expect(grants).toHaveLength(2);
    expect(grants[1]!.querySelector('sl-select')).toBeNull();
    expect(grants[1]!.querySelector('.permission')?.textContent?.trim()).toBe('Can manage');
    expect(button(el, 'Remove', grants[1]!)).toBeTruthy();
    for (const sel of $$(el, 'sl-select[aria-label="Permission"]')) {
      expect(optionValues(sel)).not.toContain('admin');
    }
  });

  it('finds an active non-member hub user and grants Can view by default (ptone/scion#7732)', async () => {
    const s = mockServer({
      grants: [HOME],
      users: [{ id: 'user-outside', email: 'outside@example.com', displayName: 'Outside User' }],
    });
    const el = await mountManage(STEWARD_OWNER);
    await searchFor(el, 'out');
    const searchCall = s.calls.find((c) => c.url.startsWith('/api/v1/users?search='));
    expect(searchCall?.url).toBe('/api/v1/users?search=out&limit=10');
    $$(el, '.suggestions button')[0]!.click();
    await settle(el);
    button(el, 'Add').click();
    await settle(el);
    const posts = s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`);
    expect(posts.map((c) => c.body)).toEqual([
      { subjectKind: 'principal', subjectRef: 'user:user-outside', permission: 'read' },
    ]);
    const grants = $$(el, '.grant');
    expect(grants).toHaveLength(2);
    expect(grants[1]!.textContent).toContain('Outside User');
    expect((grants[1]!.querySelector('sl-select') as HTMLElement & { value: string }).value).toBe(
      'read'
    );
  });

  it('includes invited users marked with an Invited badge, excludes suspended/deleting, and grants access', async () => {
    const s = mockServer({
      grants: [HOME],
      users: [
        {
          id: 'user-invited',
          email: 'newcomer@example.com',
          displayName: 'New Comer',
          status: 'invited',
        },
        {
          id: 'user-active',
          email: 'active@example.com',
          displayName: 'Active User',
          status: 'active',
        },
        {
          id: 'user-suspended',
          email: 'suspended@example.com',
          displayName: 'Suspended User',
          status: 'suspended',
        },
        {
          id: 'user-deleting',
          email: 'deleting@example.com',
          displayName: 'Deleting User',
          status: 'deleting',
        },
      ],
    });
    const el = await mountManage(MANAGER);
    await searchFor(el, 'example');

    const searchCall = s.calls.find((c) => c.url.startsWith('/api/v1/users?search='));
    expect(searchCall?.url).toBe('/api/v1/users?search=example&limit=10');
    expect(searchCall?.url).not.toContain('status=active');

    const buttons = $$(el, '.suggestions button');
    expect(buttons).toHaveLength(2);

    const invitedBadge = buttons[0]!.querySelector('.status-badge.invited');
    expect(invitedBadge).not.toBeNull();
    expect(invitedBadge?.textContent?.trim()).toBe('Invited');
    expect(invitedBadge?.closest('sl-tooltip')?.getAttribute('content')).toBe(
      'Has not signed in yet. Access starts at first sign-in.'
    );
    expect(buttons[1]!.querySelector('.status-badge.invited')).toBeNull();

    (buttons[0] as HTMLButtonElement).click();
    await settle(el);
    button(el, 'Add').click();
    await settle(el);

    const posts = s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`);
    expect(posts.map((c) => c.body)).toEqual([
      { subjectKind: 'principal', subjectRef: 'user:user-invited', permission: 'read' },
    ]);
  });

  it('omits review and resets to read when a project scope is picked in Manage access', async () => {
    const s = mockServer({ grants: [HOME], cross: true, users: [] });
    const el = await mountManage(MANAGER, artifact());
    const addSelect = $(el, '.row sl-select[aria-label="Permission"]') as HTMLElement & {
      value: string;
    };
    choose(addSelect, 'review');
    await settle(el);
    await searchFor(el, 'pl');
    $$(el, '.suggestions button')[0]!.click();
    await settle(el);
    expect(optionValues(addSelect)).toEqual(['read', 'write', 'admin']);
    expect(addSelect.value).toBe('read');
    button(el, 'Add').click();
    await settle(el);
    const post = s.calls.find((c) => c.method === 'POST' && c.url === `${BASE}/grants`)!;
    expect(post.body).toEqual({ subjectKind: 'scope', subjectRef: 'proj-2', permission: 'read' });
  });

  it('changes an existing person’s level as an ordinary level change via the grant route', async () => {
    const REVIEWER: ArtifactGrant = {
      id: 'g-alex',
      subjectKind: 'principal',
      subjectRef: 'user:user-alex',
      permission: 'read',
      createdAt: '2026-10-03T12:00:00Z',
    };
    const s = mockServer({ grants: [HOME, REVIEWER] });
    const el = await mountManage(STEWARD_OWNER);
    const select = $$(el, '.grant')[1]!.querySelector('sl-select') as HTMLElement & {
      value: string;
    };
    expect(optionValues(select)).toEqual(['read', 'review', 'write']);
    choose(select, 'review');
    await settle(el);
    choose(select, 'write');
    await settle(el);
    const posts = s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`);
    expect(posts.map((c) => c.body)).toEqual([
      { subjectKind: 'principal', subjectRef: 'user:user-alex', permission: 'review' },
      { subjectKind: 'principal', subjectRef: 'user:user-alex', permission: 'write' },
    ]);
  });

  it('R4 steward (delegator): the delegator clause note', async () => {
    mockServer({ grants: [HOME] });
    const el = await mountManage(STEWARD_DELEGATOR);
    expect($(el, '.authority')!.textContent!.replace(/\s+/g, ' ').trim()).toBe(
      'You can manage access because you delegated to report-bot, the agent that owns this artifact. You cannot give Can manage or move it.'
    );
    expect(text(el)).toContain('No active links.');
    expect(button(el, 'Create link')).toBeTruthy();
    expect(text(el)).not.toContain('Create links with scion artifact share');
  });

  for (const [who, c] of [
    ['R3 project owner', STEWARD_OWNER],
    ['R4 delegator', STEWARD_DELEGATOR],
  ] as const) {
    it(`${who} steward creates a link: shown once, listed, and forgotten on close`, async () => {
      const s = mockServer({ links: [link('l-1', 7)], grants: [HOME] });
      const el = await mountManage(c);
      choose($(el, '#ttl')!, '24');
      button(el, 'Create link').click();
      await settle(el);
      const posts = s.calls.filter((x) => x.method === 'POST' && x.url === `${BASE}/links`);
      expect(posts.map((x) => x.body)).toEqual([{ ttlHours: 24 }]);
      const input = $(el, '.created sl-input') as HTMLElement & { value: string };
      expect(input.value).toBe(`${window.location.origin}/api/v1/artifacts/shared/TOKEN123`);
      expect($(el, '.created .once')!.textContent!.replace(/\s+/g, ' ').trim()).toMatch(
        /^Copy it now: the link is shown only once\. Anyone with it can view this artifact until .+ or until you revoke it\.$/
      );
      expect($$(el, 'tbody tr')).toHaveLength(2);
      expect(text(el)).toContain('2 active links; the latest expires');
      expect($(el, 'sl-alert[variant="danger"]')).toBeNull();

      el.open = false;
      await settle(el);
      expect($(el, '.created')).toBeNull();
      expect(showsToken(el)).toBe(false);
      el.open = true;
      await settle(el);
      expect($(el, '.created')).toBeNull();
      expect(showsToken(el)).toBe(false);
    });
  }

  it('a steward’s created link is forgotten when Done closes the dialog', async () => {
    mockServer({ grants: [HOME] });
    const el = await mountManage(STEWARD_OWNER);
    const closed: Event[] = [];
    el.addEventListener('artifact-share-closed', (e) => closed.push(e));
    button(el, 'Create link').click();
    await settle(el);
    expect(showsToken(el)).toBe(true);
    button(el, 'Done').click();
    await settle(el);
    expect(closed).toHaveLength(1);
    expect(showsToken(el)).toBe(false);
  });

  it('a steward is told when the link is cut to the artifact’s expiry', async () => {
    const expiresAt = new Date(Date.now() + 2 * DAY).toISOString();
    mockServer({ grants: [HOME], clamped: true });
    const el = await mountManage(STEWARD_DELEGATOR, agentOwned({ expiresAt }));
    button(el, 'Create link').click();
    await settle(el);
    expect($(el, '.created .once')!.textContent!.trim()).toBe(
      'Copy it now: the link is shown only once.'
    );
    expect($(el, '.clamped')!.textContent!.replace(/\s+/g, ' ').trim()).toMatch(
      /^The link ends .+, when the artifact expires\.$/
    );
  });

  for (const refusal of [
    {
      status: 400,
      code: 'ttl_too_long',
      message: 'the link lifetime is longer than this hub allows (at most 720 hours)',
    },
    {
      status: 409,
      code: 'too_many_links',
      message: 'the artifact already has 50 active links; revoke one first',
    },
    { status: 404, code: 'not_found', message: 'artifact not found' },
  ]) {
    it(`a steward's refused link (${refusal.status} ${refusal.code}) shows the hub's message and no link`, async () => {
      const s = mockServer({ links: [link('l-1', 7)], grants: [HOME], createError: refusal });
      const el = await mountManage(STEWARD_OWNER);
      button(el, 'Create link').click();
      await settle(el);
      expect(s.calls.filter((x) => x.method === 'POST' && x.url === `${BASE}/links`)).toHaveLength(
        1
      );
      expect($(el, 'sl-alert[variant="danger"]')!.textContent).toContain(refusal.message);
      expect($(el, '.created')).toBeNull();
      expect(showsToken(el)).toBe(false);
      expect($$(el, 'tbody tr')).toHaveLength(1);
      expect(el.open).toBe(true);
    });
  }

  it('the link summary names the latest expiry of an unsorted list', async () => {
    const links = [link('l-a', 2), link('l-b', 9), link('l-c', 5)];
    mockServer({ links, grants: [HOME] });
    const el = await mountManage(STEWARD_OWNER);
    expect(text(el)).toContain(
      `3 active links; the latest expires ${formatInstant(links[1]!.expiresAt)}.`
    );
  });

  it('the link summary keeps an unparsable expiry as before: a first one stays, a later one is skipped', async () => {
    const bad: ShareLink = { ...link('l-bad', 1), expiresAt: 'not-a-time' };
    const good = link('l-good', 9);
    mockServer({ links: [bad, good], grants: [HOME] });
    const first = await mountManage(STEWARD_OWNER);
    expect(text(first)).toContain(
      `2 active links; the latest expires ${formatInstant('not-a-time')}.`
    );
    document.body.innerHTML = '';
    mockServer({ links: [good, bad], grants: [HOME] });
    const later = await mountManage(STEWARD_OWNER);
    expect(text(later)).toContain(
      `2 active links; the latest expires ${formatInstant(good.expiresAt)}.`
    );
  });

  it('the link summary replaces an empty first expiry with the next link, as before', async () => {
    const empty: ShareLink = { ...link('l-empty', 1), expiresAt: '' };
    const good = link('l-good', 9);
    mockServer({ links: [empty, good], grants: [HOME] });
    const el = await mountManage(STEWARD_OWNER);
    expect(text(el)).toContain(
      `2 active links; the latest expires ${formatInstant(good.expiresAt)}.`
    );
  });

  it('a steward who gives review access sees the new grant in the list', async () => {
    const s = mockServer({ grants: [HOME] });
    const el = await mountManage(STEWARD_OWNER);
    expect($$(el, '.grant')).toHaveLength(1);
    await searchFor(el, 're');
    expect(s.calls.some((c) => c.url.startsWith('/api/v1/projects?search='))).toBe(false);
    $$(el, '.suggestions button')[0]!.click();
    await settle(el);
    choose($(el, '.row sl-select[aria-label="Permission"]')!, 'review');
    await settle(el);
    button(el, 'Add').click();
    await settle(el);
    const posts = s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`);
    expect(posts.map((c) => c.body)).toEqual([
      { subjectKind: 'principal', subjectRef: 'user:user-alex', permission: 'review' },
    ]);
    const grants = $$(el, '.grant');
    expect(grants).toHaveLength(2);
    expect(grants[1]!.textContent).toContain('Alex Reviewer');
    expect((grants[1]!.querySelector('sl-select') as HTMLElement & { value: string }).value).toBe(
      'review'
    );
  });

  it('a steward sees a refused review grant inline', async () => {
    mockServer({ grants: [HOME], refuseGrant: true });
    const el = await mountManage(STEWARD_OWNER);
    await searchFor(el, 're');
    $$(el, '.suggestions button')[0]!.click();
    await settle(el);
    button(el, 'Add').click();
    await settle(el);
    expect($(el, 'sl-alert[variant="danger"]')!.textContent).toContain(
      'You can view this artifact but not share it'
    );
    expect($$(el, '.granted')).toEqual([]);
  });

  it('a steward sees the grant limit inline when the artifact has too many grants', async () => {
    const s = mockServer({ grants: [HOME], grantsFull: true });
    const el = await mountManage(STEWARD_OWNER);
    await searchFor(el, 're');
    $$(el, '.suggestions button')[0]!.click();
    await settle(el);
    button(el, 'Add').click();
    await settle(el);
    expect(s.calls.filter((c) => c.method === 'POST')).toHaveLength(1);
    expect($(el, 'sl-alert[variant="danger"]')!.textContent).toContain(
      'the artifact already has 100 grants; remove one first'
    );
    expect($$(el, '.granted')).toEqual([]);
    expect(button(el, 'Add').hasAttribute('disabled')).toBe(false);
  });

  it('no capabilities: an empty dialog that requests nothing', async () => {
    const s = mockServer({ links: [link('l-1', 7)] });
    const el = await mountManage(null);
    expect(headings(el)).toEqual([]);
    expect($(el, '.authority')).toBeNull();
    expect($(el, '.picker')).toBeNull();
    expect(s.calls.filter((c) => c.url.startsWith(BASE))).toEqual([]);
  });

  it('labels bounded review grants with requesting agent slug and keeps sponsor grants plain Can review, both removable (ptone/scion#5550)', async () => {
    const bounded: ArtifactGrant = {
      id: 'g-bounded',
      subjectKind: 'principal',
      subjectRef: 'user:user-priya',
      permission: 'review',
      createdAt: '2026-10-08T12:00:00Z',
      createdBy: 'system:review_request',
    };
    const sponsor: ArtifactGrant = {
      id: 'g-sponsor',
      subjectKind: 'principal',
      subjectRef: 'user:user-alex',
      permission: 'review',
      createdAt: '2026-10-08T12:00:00Z',
      createdBy: 'system:sponsor_review',
    };

    // Manager (edit) mode
    const s1 = mockServer({ grants: [HOME, bounded, sponsor] });
    const el1 = await mountManage(MANAGER, agentOwned());
    const rows1 = $$(el1, '.grant');
    expect(rows1).toHaveLength(3);
    expect(rows1[1]!.querySelector('.grant-bounded')?.textContent?.trim()).toBe(
      'Can review · requested by agent report-bot · while they have a project role'
    );
    expect(rows1[1]!.querySelector('sl-button')?.textContent?.trim()).toBe('Remove');
    expect(rows1[2]!.querySelector('.grant-bounded')).toBeNull();
    expect(rows1[2]!.textContent).toContain('Can review');
    expect(rows1[2]!.querySelector('sl-button')?.textContent?.trim()).toBe('Remove');

    // Removing the bounded grant hits the existing DELETE /grants/{id} endpoint.
    (rows1[1]!.querySelector('sl-button') as HTMLElement).click();
    await settle(el1);
    expect(
      s1.calls.some((c) => c.method === 'DELETE' && c.url === `${BASE}/grants/g-bounded`)
    ).toBe(true);
    expect($$(el1, '.grant')).toHaveLength(2);
    el1.remove();

    // Steward (bounded) mode
    mockServer({ grants: [HOME, bounded, sponsor] });
    const el2 = await mountManage(STEWARD_OWNER, agentOwned());
    const rows2 = $$(el2, '.grant');
    expect(rows2).toHaveLength(3);
    expect(rows2[1]!.querySelector('.grant-bounded')?.textContent?.trim()).toBe(
      'Can review · requested by agent report-bot · while they have a project role'
    );
    expect(rows2[1]!.querySelector('sl-button')?.textContent?.trim()).toBe('Remove');
    expect(rows2[2]!.querySelector('.grant-bounded')).toBeNull();
    expect((rows2[2]!.querySelector('sl-select') as HTMLElement & { value: string }).value).toBe(
      'review'
    );
    expect(optionValues(rows2[2]!.querySelector('sl-select')!)).toEqual([
      'read',
      'review',
      'write',
    ]);
  });

  it('drops the owner slug on bounded grants created before a transfer and keeps it for grants created after', async () => {
    const transferredAt = '2026-10-10T00:00:00Z';
    const beforeTransfer: ArtifactGrant = {
      id: 'g-bounded-old',
      subjectKind: 'principal',
      subjectRef: 'user:user-priya',
      permission: 'review',
      createdAt: '2026-10-08T12:00:00Z',
      createdBy: 'system:review_request',
    };
    const afterTransfer: ArtifactGrant = {
      id: 'g-bounded-new',
      subjectKind: 'principal',
      subjectRef: 'user:user-alex',
      permission: 'review',
      createdAt: '2026-10-12T12:00:00Z',
      createdBy: 'system:review_request',
    };
    const transferredArt = agentOwned({
      formerOwnerKind: 'agent',
      formerOwnerRef: 'agent-old',
      transferredAt,
    });

    // Only a pre-transfer bounded grant: slug-less label, and no owner-agent name prefetch.
    const s1 = mockServer({ grants: [HOME, beforeTransfer] });
    const el1 = await mountManage(MANAGER, transferredArt);
    const rows1 = $$(el1, '.grant');
    expect(rows1[1]!.querySelector('.grant-bounded')?.textContent?.trim()).toBe(
      'Can review · requested by agent · while they have a project role'
    );
    expect(rows1[1]!.textContent).not.toContain('report-bot');
    expect(rows1[1]!.textContent).not.toContain('agent-old');
    expect(s1.calls.some((c) => c.url === '/api/v1/agents/agent-1')).toBe(false);
    el1.remove();

    // Post-transfer bounded grant: shows the current owner's slug.
    mockServer({ grants: [HOME, beforeTransfer, afterTransfer] });
    const el2 = await mountManage(MANAGER, transferredArt);
    const rows2 = $$(el2, '.grant');
    expect(rows2[1]!.querySelector('.grant-bounded')?.textContent?.trim()).toBe(
      'Can review · requested by agent · while they have a project role'
    );
    expect(rows2[2]!.querySelector('.grant-bounded')?.textContent?.trim()).toBe(
      'Can review · requested by agent report-bot · while they have a project role'
    );
  });

  describe('post-grant review-request confirmation (ptone/scion#11304)', () => {
    async function mountWithGate(
      capabilities: AccessCapabilities,
      canRequestReview: boolean,
      a: Artifact = agentOwned()
    ): Promise<ScionArtifactShareDialog> {
      const el = document.createElement('scion-artifact-share-dialog') as ScionArtifactShareDialog;
      el.artifact = a;
      el.currentUserId = 'user-me';
      el.mode = 'manage';
      el.capabilities = capabilities;
      el.canRequestReview = canRequestReview;
      document.body.appendChild(el);
      el.open = true;
      await settle(el);
      return el;
    }

    async function addFirstSuggestion(
      el: ScionArtifactShareDialog,
      q = 're',
      perm: 'read' | 'review' | 'write' | 'admin' | null = 'review'
    ): Promise<void> {
      if (perm) {
        const select = $(el, '.row sl-select[aria-label="Permission"]');
        if (select) {
          choose(select, perm);
          await settle(el);
        }
      }
      await searchFor(el, q);
      $$(el, '.suggestions button')[0]!.click();
      await settle(el);
      button(el, 'Add').click();
      await settle(el);
    }

    it('offers Send review request / Just share access after Can review grant when gate is open', async () => {
      const s = mockServer({ grants: [HOME] });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      // Grant succeeded and no review request has been sent yet.
      expect(s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`)).toHaveLength(
        1
      );
      expect(
        s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/review-requests`)
      ).toHaveLength(0);

      const offer = $(el, '.review-offer');
      expect(offer).not.toBeNull();
      expect(offer!.textContent).toContain('Alex Reviewer');
      expect(button(el, 'Send review request', offer!)).toBeTruthy();
      expect(button(el, 'Just share access', offer!)).toBeTruthy();
    });

    it('does NOT offer the prompt when canRequestReview gate is closed', async () => {
      const s = mockServer({ grants: [HOME] });
      const el = await mountWithGate(STEWARD_OWNER, false);
      await addFirstSuggestion(el);

      expect(s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`)).toHaveLength(
        1
      );
      expect($(el, '.review-offer')).toBeNull();
      expect($$(el, '.grant')).toHaveLength(2);
    });

    it('does NOT offer the prompt when artifact has no published version (currentSeq === 0)', async () => {
      mockServer({ grants: [HOME] });
      const el = await mountWithGate(STEWARD_OWNER, true, agentOwned({ currentSeq: 0 }));
      await addFirstSuggestion(el);

      expect($(el, '.review-offer')).toBeNull();
      expect($$(el, '.grant')).toHaveLength(2);
    });

    it('does NOT offer the prompt when granting Can review to the signed-in user (self)', async () => {
      mockServer({
        grants: [HOME],
        users: [{ id: 'user-me', email: 'me@example.com', displayName: 'Me Myself' }],
      });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el, 'me');

      expect($(el, '.review-offer')).toBeNull();
      expect($$(el, '.grant')).toHaveLength(2);
    });

    it('does NOT offer the prompt for Can view (read) grant even when gate is open', async () => {
      for (const [capsRole, art] of [
        [MANAGER, artifact()],
        [STEWARD_OWNER, agentOwned()],
      ] as const) {
        const s = mockServer({ grants: [HOME] });
        const el = await mountWithGate(capsRole, true, art);
        await addFirstSuggestion(el, 're', 'read');

        expect(
          s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`)
        ).toHaveLength(1);
        expect($(el, '.review-offer')).toBeNull();
        el.remove();
      }
    });

    for (const perm of ['review', 'write', 'admin'] as const) {
      it(`offers the prompt for manager ${perm} grant when gate is open`, async () => {
        const s = mockServer({ grants: [HOME] });
        const el = await mountWithGate(MANAGER, true, artifact());
        await addFirstSuggestion(el, 're', perm);

        expect(
          s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`)
        ).toHaveLength(1);
        expect($(el, '.review-offer')).not.toBeNull();
        expect($(el, '.review-offer')!.textContent).toContain('Alex Reviewer');
      });
    }

    it('offers the prompt when changing an existing user from Can view to a review-capable level, and clears it on downgrade to Can view', async () => {
      const ALEX_READ: ArtifactGrant = {
        id: 'g-alex',
        subjectKind: 'principal',
        subjectRef: 'user:user-alex',
        permission: 'read',
        createdAt: '2026-10-03T12:00:00Z',
      };
      mockServer({ grants: [HOME, ALEX_READ] });
      const el = await mountWithGate(STEWARD_OWNER, true);
      const select = $$(el, '.grant')[1]!.querySelector('sl-select')!;
      choose(select, 'write');
      await settle(el);
      expect($(el, '.review-offer')).not.toBeNull();

      // Downgrading the same user back to Can view clears the open offer.
      choose(select, 'read');
      await settle(el);
      expect($(el, '.review-offer')).toBeNull();
    });

    it('does NOT offer the prompt for a project scope grant even when gate is open', async () => {
      const s = mockServer({ grants: [HOME], cross: true, users: [] });
      const el = await mountWithGate(MANAGER, true, artifact());
      await addFirstSuggestion(el, 'pl', 'write');

      expect(s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`)).toHaveLength(
        1
      );
      expect($(el, '.review-offer')).toBeNull();
    });

    it('Send review request posts to /review-requests, dispatches event, announces result, and prevents double-send', async () => {
      const s = mockServer({ grants: [HOME], holdReviewRequest: true });
      const el = await mountWithGate(STEWARD_OWNER, true);
      const requested: CustomEvent[] = [];
      el.addEventListener('artifact-review-requested', (e) => requested.push(e as CustomEvent));

      await addFirstSuggestion(el);
      const offer = $(el, '.review-offer')!;
      const sendBtn = button(el, 'Send review request', offer);
      const skipBtn = button(el, 'Just share access', offer);

      // Click twice while in flight: must send only once.
      sendBtn.click();
      await el.updateComplete;
      expect(sendBtn.hasAttribute('loading')).toBe(true);
      expect(skipBtn.hasAttribute('disabled')).toBe(true);
      sendBtn.click();
      await el.updateComplete;

      const reqPosts = s.calls.filter(
        (c) => c.method === 'POST' && c.url === `${BASE}/review-requests`
      );
      expect(reqPosts).toHaveLength(1);
      expect(reqPosts[0]!.body).toEqual({ reviewers: ['user:user-alex'] });

      s.releaseReviewRequest!();
      await settle(el);

      expect(requested).toHaveLength(1);
      expect($(el, '.review-offer-status')!.getAttribute('role')).toBe('status');
      expect($(el, '.review-offer-status')!.textContent).toContain(
        'Review request sent to Alex Reviewer'
      );
      // Action buttons removed after completion so it cannot be double-sent.
      expect($(el, '.review-offer')).toBeNull();
    });

    it('Just share access dismisses the prompt without calling /review-requests and keeps the grant', async () => {
      const s = mockServer({ grants: [HOME] });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      const offer = $(el, '.review-offer')!;
      button(el, 'Just share access', offer).click();
      await settle(el);

      expect($(el, '.review-offer')).toBeNull();
      expect(
        s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/review-requests`)
      ).toHaveLength(0);
      expect($$(el, '.grant')).toHaveLength(2);
    });

    it('handles duplicate pending review request (outcome: unchanged) cleanly without error', async () => {
      mockServer({
        grants: [HOME],
        reviewRequestResults: [
          { reviewer: 'user:user-alex', outcome: 'unchanged', notified: false },
        ],
      });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await settle(el);

      expect($(el, '.review-offer')).toBeNull();
      expect($(el, '.review-offer-status')!.textContent).toContain(
        'already open for Alex Reviewer'
      );
      expect($(el, 'sl-alert[variant="danger"]')).toBeNull();
    });

    it('handles reminder outcome (outcome: reminded) cleanly', async () => {
      mockServer({
        grants: [HOME],
        reviewRequestResults: [{ reviewer: 'user:user-alex', outcome: 'reminded', notified: true }],
      });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await settle(el);

      expect($(el, '.review-offer')).toBeNull();
      expect($(el, '.review-offer-status')!.textContent).toContain(
        'Reminder sent to Alex Reviewer'
      );
    });

    it('keeps grant and shows clear error on HTTP failure, allowing retry without double-send', async () => {
      const s = mockServer({
        grants: [HOME],
        reviewRequestError: { status: 503, code: 'unavailable', message: 'service unavailable' },
      });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await settle(el);

      // Grant is preserved.
      expect($$(el, '.grant')).toHaveLength(2);
      // Error is shown clearly in the offer.
      const offer = $(el, '.review-offer')!;
      expect(offer).not.toBeNull();
      expect(offer.textContent).toContain('service unavailable');
      expect(offer.textContent).toContain('Access was granted');
      expect(button(el, 'Retry', offer)).toBeTruthy();
      expect(button(el, 'Just share access', offer)).toBeTruthy();

      // Retry succeeds and does not re-POST /grants.
      s.reviewRequestError = undefined;
      button(el, 'Retry', offer).click();
      await settle(el);

      expect(s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/grants`)).toHaveLength(
        1
      );
      expect(
        s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/review-requests`)
      ).toHaveLength(2);
      expect($(el, '.review-offer')).toBeNull();
      expect($(el, '.review-offer-status')!.textContent).toContain(
        'Review request sent to Alex Reviewer'
      );
    });

    it('keeps grant and shows refusal message on per-reviewer refusal (terminal vs retryable)', async () => {
      const s = mockServer({
        grants: [HOME],
        reviewRequestResults: [
          {
            reviewer: 'user:user-alex',
            outcome: 'refused',
            code: 'reviewer_unavailable',
            notified: false,
          },
        ],
      });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await settle(el);

      expect($$(el, '.grant')).toHaveLength(2);
      const offer = $(el, '.review-offer')!;
      expect(offer.textContent).toContain('Reviewer unavailable');
      // Terminal refusal: no Retry button, only Dismiss.
      expect(
        Array.from(offer.querySelectorAll('sl-button')).map((b) => b.textContent!.trim())
      ).toEqual(['Dismiss']);

      button(el, 'Dismiss', offer).click();
      await settle(el);
      expect($(el, '.review-offer')).toBeNull();
      expect(
        s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/review-requests`)
      ).toHaveLength(1);
    });

    it('offers Retry on transient per-reviewer refusal (code: unavailable) and succeeds on retry', async () => {
      const s = mockServer({
        grants: [HOME],
        reviewRequestResults: [
          {
            reviewer: 'user:user-alex',
            outcome: 'refused',
            code: 'unavailable',
            notified: false,
          },
        ],
      });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await settle(el);

      const offer = $(el, '.review-offer')!;
      expect(offer.textContent).toContain('Temporarily unavailable');
      expect(button(el, 'Retry', offer)).toBeTruthy();

      s.reviewRequestResults = undefined;
      button(el, 'Retry', offer).click();
      await settle(el);

      expect($(el, '.review-offer')).toBeNull();
      expect($(el, '.review-offer-status')!.textContent).toContain(
        'Review request sent to Alex Reviewer'
      );
      expect(
        s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/review-requests`)
      ).toHaveLength(2);
    });

    it('moves focus to Send review request when the confirmation appears', async () => {
      mockServer({ grants: [HOME] });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      const sendBtn = $(el, '.review-offer-send');
      expect(sendBtn).not.toBeNull();
      expect(el.shadowRoot!.activeElement).toBe(sendBtn);
    });

    it('resets any pending offer on dialog close and ignores stale in-flight response', async () => {
      const s = mockServer({ grants: [HOME], holdReviewRequest: true });
      const el = await mountWithGate(STEWARD_OWNER, true);
      const requested: Event[] = [];
      el.addEventListener('artifact-review-requested', (e) => requested.push(e));

      await addFirstSuggestion(el);
      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await el.updateComplete;

      // Close while in-flight.
      el.open = false;
      await settle(el);

      // Resolve after close.
      s.releaseReviewRequest!();
      await settle(el);
      expect(requested).toHaveLength(0);

      // Reopen: clean state, no stale offer or status.
      el.open = true;
      await settle(el);
      expect($(el, '.review-offer')).toBeNull();
      expect($(el, '.review-offer-status')).toBeNull();
    });

    it('clears the open offer when the matching grant is removed, but keeps it when another grant is removed', async () => {
      const otherGrant: ArtifactGrant = {
        id: 'g-priya',
        subjectKind: 'principal',
        subjectRef: 'user:user-priya',
        permission: 'review',
        createdAt: '2026-10-08T12:00:00Z',
      };
      const alexGrant: ArtifactGrant = {
        id: 'g-alex',
        subjectKind: 'principal',
        subjectRef: 'user:user-alex',
        permission: 'review',
        createdAt: '2026-10-08T12:01:00Z',
      };
      const s = mockServer({ grants: [HOME, otherGrant] });
      const el = await mountWithGate(STEWARD_OWNER, true);

      // Simulate grant list reload returning the newly added grant alongside the existing one.
      s.grants = [HOME, otherGrant, alexGrant];
      await addFirstSuggestion(el);
      expect($(el, '.review-offer')).not.toBeNull();
      expect($$(el, '.grant')).toHaveLength(3);

      // Removing a different principal's grant keeps the open offer.
      const priyaRow = $$(el, '.grant')[1]!;
      (priyaRow.querySelector('sl-button') as HTMLElement).click();
      await settle(el);
      expect($(el, '.review-offer')).not.toBeNull();

      // Removing the matching principal's grant dismisses the open offer so no request can be sent.
      const alexRow = $$(el, '.grant')[1]!;
      (alexRow.querySelector('sl-button') as HTMLElement).click();
      await settle(el);
      expect($(el, '.review-offer')).toBeNull();
      expect(
        s.calls.filter((c) => c.method === 'POST' && c.url === `${BASE}/review-requests`)
      ).toHaveLength(0);
    });

    it('clears the open offer on artifact version change or gate close, but keeps it on metadata-only update', async () => {
      mockServer({ grants: [HOME] });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);
      expect($(el, '.review-offer')).not.toBeNull();

      // Metadata-only update (same id and currentSeq, e.g. retention save) keeps the offer.
      el.artifact = { ...el.artifact!, expiresAt: '2026-12-31T00:00:00Z' };
      await settle(el);
      expect($(el, '.review-offer')).not.toBeNull();

      // Version change invalidates the offer.
      el.artifact = { ...el.artifact!, currentSeq: (el.artifact!.currentSeq ?? 0) + 1 };
      await settle(el);
      expect($(el, '.review-offer')).toBeNull();

      // Re-add and verify switching artifact id invalidates the offer.
      await addFirstSuggestion(el);
      expect($(el, '.review-offer')).not.toBeNull();
      el.artifact = { ...el.artifact!, id: 'art-other' };
      await settle(el);
      expect($(el, '.review-offer')).toBeNull();

      // Re-add and verify closing the gate while open invalidates the offer.
      el.artifact = agentOwned();
      await settle(el);
      await addFirstSuggestion(el);
      expect($(el, '.review-offer')).not.toBeNull();
      el.canRequestReview = false;
      await settle(el);
      expect($(el, '.review-offer')).toBeNull();
    });

    it('does NOT dispatch artifact-review-requested on per-reviewer refusal', async () => {
      mockServer({
        grants: [HOME],
        reviewRequestResults: [
          {
            reviewer: 'user:user-alex',
            outcome: 'refused',
            code: 'reviewer_unavailable',
            notified: false,
          },
        ],
      });
      const el = await mountWithGate(STEWARD_OWNER, true);
      const requested: Event[] = [];
      el.addEventListener('artifact-review-requested', (e) => requested.push(e));

      await addFirstSuggestion(el);
      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await settle(el);

      expect(requested).toHaveLength(0);
    });

    it('restores focus to Retry/Dismiss on error and to the search input on dismissal and completion', async () => {
      const s = mockServer({
        grants: [HOME],
        reviewRequestError: { status: 503, code: 'unavailable', message: 'service unavailable' },
      });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      // Retryable HTTP error -> focuses Retry.
      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await settle(el);
      const retryBtn = button(el, 'Retry', $(el, '.review-offer')!);
      expect(el.shadowRoot!.activeElement).toBe(retryBtn);

      // Terminal refusal -> focuses Dismiss.
      s.reviewRequestError = undefined;
      s.reviewRequestResults = [
        {
          reviewer: 'user:user-alex',
          outcome: 'refused',
          code: 'reviewer_unavailable',
          notified: false,
        },
      ];
      retryBtn.click();
      await settle(el);
      const dismissBtn = button(el, 'Dismiss', $(el, '.review-offer')!);
      expect(el.shadowRoot!.activeElement).toBe(dismissBtn);

      // Dismissal -> restores focus to the people search input.
      dismissBtn.click();
      await settle(el);
      const searchInput = $(el, '.picker sl-input');
      expect(searchInput).not.toBeNull();
      expect(el.shadowRoot!.activeElement).toBe(searchInput);

      // Completion -> restores focus to the people search input.
      s.reviewRequestResults = undefined;
      await addFirstSuggestion(el);
      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await settle(el);
      expect($(el, '.review-offer')).toBeNull();
      expect(el.shadowRoot!.activeElement).toBe($(el, '.picker sl-input'));
    });

    it('reports reminder recorded (notification skipped) when outcome is reminded with notifySkipped', async () => {
      mockServer({
        grants: [HOME],
        reviewRequestResults: [
          {
            reviewer: 'user:user-alex',
            outcome: 'reminded',
            notified: false,
            notifySkipped: 'rate_limited',
          },
        ],
      });
      const el = await mountWithGate(STEWARD_OWNER, true);
      await addFirstSuggestion(el);

      button(el, 'Send review request', $(el, '.review-offer')!).click();
      await settle(el);

      expect($(el, '.review-offer')).toBeNull();
      const statusText = $(el, '.review-offer-status')!.textContent!;
      expect(statusText).toContain('Reminder recorded for Alex Reviewer (notification skipped)');
      expect(statusText).not.toContain('Reminder sent');
    });
  });

  describe('re-copyable and extendable share links (ptone/scion#11642)', () => {
    it('reveals and hides a retrievable link and clears revealed URLs on close', async () => {
      const retrievable: ShareLink = {
        ...link('l-recopy', 5),
        retrievable: true,
        canReveal: true,
        canExtend: true,
      };
      const s = mockServer({ links: [retrievable] });
      const el = await mount();

      const showBtn = $(el, '.link-reveal-btn') as HTMLElement | null;
      expect(showBtn).not.toBeNull();
      expect($(el, '.revealed-link-input')).toBeNull();

      showBtn!.click();
      await settle(el);

      const revealCalls = s.calls.filter((c) => c.url.endsWith('/links/l-recopy/reveal'));
      expect(revealCalls).toHaveLength(1);
      const input = $(el, '.revealed-link-input') as HTMLInputElement | null;
      expect(input).not.toBeNull();
      expect(input!.value).toContain('/api/v1/artifacts/shared/REVEALED-l-recopy');

      // Clicking Hide clears the revealed URL.
      ($(el, '.link-reveal-btn') as HTMLElement).click();
      await settle(el);
      expect($(el, '.revealed-link-input')).toBeNull();

      // Re-reveal and close programmatically: revealed URL must be cleared immediately
      // from memory and hidden DOM before reopening.
      ($(el, '.link-reveal-btn') as HTMLElement).click();
      await settle(el);
      expect($(el, '.revealed-link-input')).not.toBeNull();

      el.open = false;
      await settle(el);
      expect($(el, '.revealed-link-input')).toBeNull();
    });

    it('clears revealed URLs immediately on artifact switch while open and on disconnect', async () => {
      const retrievable: ShareLink = {
        ...link('l-switch', 5),
        retrievable: true,
        canReveal: true,
        canExtend: true,
      };
      mockServer({ links: [retrievable] });
      const el = await mount();

      ($(el, '.link-reveal-btn') as HTMLElement).click();
      await settle(el);
      expect($(el, '.revealed-link-input')).not.toBeNull();

      // Switch artifact while open -> revealed URL is cleared immediately.
      el.artifact = artifact({ id: '00000000-0000-4000-8000-000000000002' });
      await settle(el);
      expect($(el, '.revealed-link-input')).toBeNull();

      // Switch back, reveal again, and disconnect -> revealed URL is cleared immediately.
      el.artifact = artifact({ id: ID });
      await settle(el);
      ($(el, '.link-reveal-btn') as HTMLElement).click();
      await settle(el);
      expect($(el, '.revealed-link-input')).not.toBeNull();

      el.remove();
      await settle(el);
      expect($(el, '.revealed-link-input')).toBeNull();
    });

    it('renders plain non-retrievable notice for pre-change links and hides actions for non-creators', async () => {
      const preChange: ShareLink = {
        ...link('l-legacy', 5),
        retrievable: false,
        canReveal: false,
        canExtend: true,
      };
      const nonCreator: ShareLink = {
        ...link('l-other', 5),
        createdBy: 'user:other-user',
        retrievable: true,
        canReveal: false,
        canExtend: false,
      };
      mockServer({ links: [preChange, nonCreator] });
      const el = await mount();

      // Each active link renders as a single <tr> by default (including non-retrievable links).
      expect(
        el.shadowRoot!.querySelectorAll('section[aria-labelledby="links-heading"] tbody tr')
      ).toHaveLength(2);
      expect($(el, '.link-reveal-btn')).toBeNull();
      expect($(el, '.link-copy-btn')).toBeNull();
      // Only the pre-change link has canExtend: true.
      expect(el.shadowRoot!.querySelectorAll('.link-extend-btn')).toHaveLength(1);
      expect($(el, '.link-notice')?.textContent).toContain('Created before re-copy was available');
    });

    it('extends an active link via inline picker and updates expiry in place', async () => {
      const active: ShareLink = {
        ...link('l-ext', 2),
        retrievable: true,
        canReveal: true,
        canExtend: true,
      };
      const s = mockServer({
        links: [active],
        clamped: true,
      });
      const el = await mount();

      ($(el, '.link-extend-btn') as HTMLElement).click();
      await settle(el);
      expect($(el, '.link-extend-max')?.textContent?.replace(/\s+/g, ' ').trim()).toContain(
        'Up to '
      );

      ($(el, '.extend-confirm-btn') as HTMLElement).click();
      await settle(el);

      const extCalls = s.calls.filter((c) => c.url.endsWith('/links/l-ext/extend'));
      expect(extCalls).toHaveLength(1);
      expect(extCalls[0].method).toBe('POST');
      expect($(el, '.extend-confirm-btn')).toBeNull();
      expect($(el, 'sl-alert.clamped')?.textContent).toContain('artifact expiry');
    });
  });
});
