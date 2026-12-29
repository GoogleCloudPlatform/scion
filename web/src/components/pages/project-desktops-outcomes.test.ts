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
 * Project desktops list: Create same-action retry across dismiss/reopen,
 * typed Create errors, and every Delete outcome. Responses use the shapes
 * pkg/hub/desktops writes.
 */

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import { DESKTOPS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import { showToast } from '../../utils/toast.js';
import type { PageData } from '../../shared/types.js';
import type { ScionPageProjectDesktops } from './project-desktops.js';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

type Internals = HTMLElement & {
  pageData: PageData | null;
  projectId: string;
  updateComplete: Promise<boolean>;
  openCreateDialog(): void;
  closeCreateDialog(): void;
  handleCreateSubmit(e: Event): Promise<void>;
  createName: string;
  createBrokerId: string;
  createDialogOpen: boolean;
  createError: { code: string } | null;
  desktops: Array<{ id: string }>;
};

type Responder = () => Response | Promise<Response>;

const RAW_HUB_DETAIL = 'runtime broker "broker-internal-7f3a" raw detail';

const json = (status: number, body: unknown): Response =>
  new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });

const hubError =
  (status: number, code: string): Responder =>
  () =>
    json(status, { error: { code, message: RAW_HUB_DETAIL } });

const desktopRow = (id: string, name: string): Record<string, unknown> => ({
  id,
  project_id: 'proj-1',
  name,
  status: 'paused',
  control_state: 'paused',
  session_generation: 1,
  control_generation: 1,
  control_paused: true,
  frame_ready: true,
  gray_screen_detected: false,
  viewer_count: 0,
  stream_path: `/api/v1/desktops/${id}/stream`,
  participants: [
    { principal_id: 'owner-1', principal_kind: 'human', role: 'owner' },
    { principal_id: 'viewer-1', principal_kind: 'human', role: 'viewer' },
  ],
});

const created =
  (name: string): Responder =>
  () =>
    json(201, desktopRow(`desk-${name}`, name));

const pageDataFor = (userId: string, projectId = 'proj-1'): PageData => ({
  path: `/projects/${projectId}/desktops`,
  title: 'Desktops',
  user: { id: userId, email: `${userId}@example.com`, name: userId },
});

interface Harness {
  el: Internals;
  createIds: string[];
  createBodies: Array<Record<string, unknown>>;
  deleteUrls: string[];
  listCalls: () => number;
  setList: (rows: Array<Record<string, unknown>>) => void;
}

async function mount(opts: {
  userId?: string;
  posts?: Responder[];
  deletes?: Responder[];
  list?: Array<Record<string, unknown>>;
}): Promise<Harness> {
  const posts = [...(opts.posts ?? [])];
  const deletes = [...(opts.deletes ?? [])];
  let list = opts.list ?? [];
  let lists = 0;
  const createIds: string[] = [];
  const createBodies: Array<Record<string, unknown>> = [];
  const deleteUrls: string[] = [];
  vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    if (url.includes('/auth/admin-status')) {
      return json(200, { isAdmin: false, isSuperAdmin: false, permissions: [] });
    }
    if (init?.method === 'POST' && url.endsWith('/api/v1/projects/proj-1/desktops')) {
      const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<
        string,
        unknown
      >;
      createBodies.push(body);
      createIds.push(body.request_id as string);
      const next = posts.shift();
      if (!next) throw new Error('unexpected extra create POST');
      return next();
    }
    if (init?.method === 'DELETE' && url.includes('/api/v1/desktops/')) {
      deleteUrls.push(url);
      const next = deletes.shift();
      if (!next) throw new Error('unexpected extra DELETE');
      return next();
    }
    if (url.includes('/api/v1/projects/proj-1/desktops')) {
      lists += 1;
      return json(200, { desktops: list });
    }
    return json(200, { id: 'proj-1', name: 'Demo' });
  });
  const page = document.createElement(
    'scion-page-project-desktops'
  ) as ScionPageProjectDesktops as unknown as Internals;
  page.projectId = 'proj-1';
  page.pageData = pageDataFor(opts.userId ?? 'owner-1');
  document.body.appendChild(page);
  await vi.waitFor(() => {
    expect(page.shadowRoot?.querySelector('[data-testid="desktops-loading"]')).toBeNull();
  });
  await new Promise((r) => setTimeout(r, 20));
  await page.updateComplete;
  return {
    el: page,
    createIds,
    createBodies,
    deleteUrls,
    listCalls: () => lists,
    setList: (rows) => {
      list = rows;
    },
  };
}

const q = (el: Element, testId: string): Element | null | undefined =>
  el.shadowRoot?.querySelector(`[data-testid="${testId}"]`);

const submit = async (el: Internals): Promise<void> => {
  await el.handleCreateSubmit(new Event('submit'));
  await el.updateComplete;
};

const dismiss = async (el: Internals): Promise<void> => {
  el.closeCreateDialog();
  await el.updateComplete;
};

const reopen = async (el: Internals): Promise<void> => {
  el.openCreateDialog();
  await el.updateComplete;
};

const lastToast = (): [string, string] => {
  const calls = vi.mocked(showToast).mock.calls;
  const last = calls[calls.length - 1];
  return [String(last?.[0]), String(last?.[1])];
};

beforeAll(async () => {
  // The real Shoelace button, so a Retry click submits the form the way it does in the app.
  await import('@shoelace-style/shoelace/dist/components/button/button.js');
  await import('./project-desktops.js');
});

beforeEach(() => {
  vi.restoreAllMocks();
  vi.mocked(showToast).mockClear();
  clearAdminStatus();
  setFeatureFlag(DESKTOPS_FLAG, true);
});

afterEach(() => {
  document.body.innerHTML = '';
  clearAdminStatus();
  setFeatureFlag(DESKTOPS_FLAG, false);
});

describe('project desktops Create: same-action retry across dismiss and reopen', () => {
  it('an uncertain create stays visibly retryable after dismiss and reopens as an explicit retry with the same request ID', async () => {
    const { el, createIds } = await mount({
      posts: [hubError(503, 'broker_create_uncertain'), created('QA Box')],
    });
    await reopen(el);
    el.createName = 'QA Box';
    el.createBrokerId = 'broker-a';
    await submit(el);
    expect(el.createError?.code).toBe('broker_create_uncertain');

    await dismiss(el);
    expect(el.createDialogOpen).toBe(false);
    const notice = q(el, 'create-retry-notice');
    expect(notice?.textContent).toContain('Result uncertain');

    await reopen(el);
    // Reopening never submits by itself.
    expect(createIds).toHaveLength(1);
    expect(el.createName).toBe('QA Box');
    expect(el.createBrokerId).toBe('broker-a');
    expect(q(el, 'create-desktop-error')?.textContent).toContain('Result uncertain');
    expect(q(el, 'create-desktop-submit')?.textContent?.trim()).toBe('Retry');
    expect(q(el, 'create-desktop-new-intent')).not.toBeNull();

    await submit(el);
    expect(createIds).toHaveLength(2);
    expect(createIds[1]).toBe(createIds[0]);
    expect(el.createDialogOpen).toBe(false);
    expect(el.desktops.map((d) => d.id)).toEqual(['desk-QA Box']);
    expect(q(el, 'create-retry-notice')).toBeNull();
  });

  it('a deliberate new desktop after an uncertain create gets a fresh request ID even with the same name', async () => {
    const { el, createIds } = await mount({
      posts: [hubError(504, ''), created('QA Box')],
    });
    await reopen(el);
    el.createName = 'QA Box';
    await submit(el);
    await dismiss(el);
    await reopen(el);

    (q(el, 'create-desktop-new-intent') as HTMLElement).click();
    await el.updateComplete;
    expect(el.createName).toBe('');
    expect(q(el, 'create-desktop-error')).toBeNull();

    el.createName = 'QA Box';
    await submit(el);
    expect(createIds).toHaveLength(2);
    expect(createIds[1]).not.toBe(createIds[0]);
  });

  it('a definitive refusal stays visible across reopen, and its retry uses a fresh request ID', async () => {
    const { el, createIds } = await mount({
      posts: [hubError(409, 'desktop_budget_exhausted'), created('QA Box')],
    });
    await reopen(el);
    el.createName = 'QA Box';
    await submit(el);
    await dismiss(el);
    expect(q(el, 'create-retry-notice')?.textContent).toContain('Desktop budget is full');

    await reopen(el);
    expect(el.createName).toBe('QA Box');
    expect(q(el, 'create-desktop-error')?.textContent).toContain('Desktop budget is full');
    await submit(el);
    expect(createIds[1]).not.toBe(createIds[0]);
  });

  it('a denied retry after an uncertain create keeps the request, and the same actor recovers it after dismiss and reopen', async () => {
    const { el, createIds } = await mount({
      posts: [
        hubError(502, 'broker_create_uncertain'),
        hubError(403, 'participant_not_eligible'),
        created('QA Box'),
      ],
    });
    await reopen(el);
    el.createName = 'QA Box';
    await submit(el);
    await submit(el);
    expect(el.createError?.code).toBe('participant_not_eligible');
    const err = q(el, 'create-desktop-error')?.textContent ?? '';
    expect(err).toContain('You cannot create desktops in this project');
    // A denial cannot disprove the earlier, possibly committed attempt.
    expect(q(el, 'create-desktop-earlier-uncertain')).not.toBeNull();
    expect(el.desktops).toHaveLength(0);

    await dismiss(el);
    await reopen(el);
    expect(q(el, 'create-desktop-earlier-uncertain')).not.toBeNull();
    await submit(el);
    expect(createIds).toHaveLength(3);
    expect(new Set(createIds).size).toBe(1);
    expect(el.desktops.map((d) => d.id)).toEqual(['desk-QA Box']);
  });

  it('a different signed-in actor never sees or reuses the previous actor’s unresolved create', async () => {
    const { el, createIds } = await mount({
      posts: [hubError(503, ''), created('QA Box')],
    });
    await reopen(el);
    el.createName = 'QA Box';
    await submit(el);
    await dismiss(el);
    expect(q(el, 'create-retry-notice')).not.toBeNull();

    el.pageData = pageDataFor('owner-2');
    await el.updateComplete;
    expect(q(el, 'create-retry-notice')).toBeNull();

    await reopen(el);
    expect(el.createName).toBe('');
    expect(q(el, 'create-desktop-error')).toBeNull();
    el.createName = 'QA Box';
    await submit(el);
    expect(createIds[1]).not.toBe(createIds[0]);
  });

  it('a project change discards the unresolved create', async () => {
    const { el } = await mount({ posts: [hubError(503, '')] });
    await reopen(el);
    el.createName = 'QA Box';
    await submit(el);
    el.projectId = 'proj-2';
    await el.updateComplete;
    expect(el.createError).toBeNull();
    expect(el.createName).toBe('');
    expect(el.createDialogOpen).toBe(false);
  });

  it('an answer that arrives after the actor changed is never applied or shown', async () => {
    let resolve: (r: Response) => void = () => {};
    const { el } = await mount({
      posts: [() => new Promise<Response>((r) => (resolve = r))],
    });
    await reopen(el);
    el.createName = 'QA Box';
    const pending = submit(el);
    el.pageData = pageDataFor('owner-2');
    await el.updateComplete;
    resolve(json(201, desktopRow('desk-x', 'QA Box')));
    await pending;
    expect(el.desktops).toHaveLength(0);
    expect(el.createError).toBeNull();
    expect(showToast).not.toHaveBeenCalled();
  });
});

describe('project desktops Create: retry after editing', () => {
  type Trigger = 'Retry button' | 'Enter';

  /** Submits the dialog the way the user would: the Retry submit button or Enter in a field. */
  async function trigger(el: Internals, how: Trigger, calls: string[]): Promise<void> {
    const before = calls.length;
    if (how === 'Retry button') {
      const button = q(el, 'create-desktop-submit') as HTMLElement;
      expect(button.textContent?.trim()).toBe('Retry');
      button.click();
    } else {
      // Enter in a field submits the enclosing form.
      const form = el.shadowRoot?.querySelector('form') as HTMLFormElement;
      form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    }
    await vi.waitFor(() => expect(calls.length).toBe(before + 1));
    await vi.waitFor(() => expect((el as unknown as { creating: boolean }).creating).toBe(false));
    await el.updateComplete;
  }

  const edits: Array<[string, (el: Internals) => void]> = [
    ['a changed name', (el) => (el.createName = 'Other Box')],
    ['a changed broker', (el) => (el.createBrokerId = 'broker-b')],
    ['whitespace-equivalent input', (el) => (el.createName = '   QA Box  ')],
    [
      'an edit that is reverted',
      (el) => {
        el.createName = 'Other Box';
        el.createName = 'QA Box';
      },
    ],
  ];

  const triggers: Trigger[] = ['Retry button', 'Enter'];

  for (const how of triggers) {
    for (const [label, edit] of edits) {
      it(`${how} after ${label} resends the original payload and request ID, and that retry succeeds`, async () => {
        const { el, createIds, createBodies } = await mount({
          posts: [hubError(503, 'broker_create_uncertain'), created('QA Box')],
        });
        await reopen(el);
        el.createName = 'QA Box';
        el.createBrokerId = 'broker-a';
        await submit(el);
        expect(el.createError?.code).toBe('broker_create_uncertain');

        // The fields are read-only while the create may have committed.
        expect(q(el, 'create-desktop-name')?.hasAttribute('readonly')).toBe(true);
        expect(q(el, 'create-desktop-broker')?.hasAttribute('readonly')).toBe(true);
        expect(q(el, 'create-desktop-locked-note')).not.toBeNull();

        edit(el);
        await el.updateComplete;
        await trigger(el, how, createIds);

        // No new request ID and no changed payload before explicit new intent.
        expect(createIds).toEqual([createIds[0], createIds[0]]);
        expect(createBodies[1]).toEqual(createBodies[0]);
        expect(createBodies[1]).toMatchObject({ name: 'QA Box', broker_id: 'broker-a' });
        // Positive: the original retry completes the create.
        expect(el.createDialogOpen).toBe(false);
        expect(el.desktops.map((d) => d.id)).toEqual(['desk-QA Box']);
      });
    }

    it(`${how} after an edit, a dismissal and a reopen still retries the original request`, async () => {
      const { el, createIds, createBodies } = await mount({
        posts: [hubError(504, ''), created('QA Box')],
      });
      await reopen(el);
      el.createName = 'QA Box';
      await submit(el);
      el.createName = 'Other Box';
      await dismiss(el);
      await reopen(el);
      await trigger(el, how, createIds);
      expect(createIds[1]).toBe(createIds[0]);
      expect(createBodies[1]).toEqual(createBodies[0]);
      expect(el.desktops.map((d) => d.id)).toEqual(['desk-QA Box']);
    });
  }

  it('only an explicit "Start a new desktop" unlocks the fields, and that new intent sends a fresh request ID with the new payload', async () => {
    const { el, createIds, createBodies } = await mount({
      posts: [hubError(503, 'broker_create_uncertain'), created('Other Box')],
    });
    await reopen(el);
    el.createName = 'QA Box';
    await submit(el);

    (q(el, 'create-desktop-new-intent') as HTMLElement).click();
    await el.updateComplete;
    expect(q(el, 'create-desktop-name')?.hasAttribute('readonly')).toBe(false);
    expect(q(el, 'create-desktop-locked-note')).toBeNull();
    expect(q(el, 'create-desktop-submit')?.textContent?.trim()).toBe('Create Desktop');

    el.createName = 'Other Box';
    await el.updateComplete;
    const form = el.shadowRoot?.querySelector('form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await vi.waitFor(() => expect(createIds).toHaveLength(2));
    expect(createIds[1]).not.toBe(createIds[0]);
    expect(createBodies[1]).toMatchObject({ name: 'Other Box' });
  });

  it('a definitive refusal never shows a Retry label over a fresh request', async () => {
    const { el } = await mount({ posts: [hubError(409, 'desktop_budget_exhausted')] });
    await reopen(el);
    el.createName = 'QA Box';
    await submit(el);
    expect(q(el, 'create-desktop-submit')?.textContent?.trim()).toBe('Create Desktop');
    expect(q(el, 'create-desktop-name')?.hasAttribute('readonly')).toBe(false);
  });
});

describe('project desktops Create: typed errors', () => {
  it.each([
    [422, 'desktop_isolated_provider_required', 'No eligible isolated provider'],
    [403, 'broker_not_linked', 'Runtime Broker is not linked to this project'],
    [422, 'no_eligible_broker', 'No eligible Runtime Broker'],
    [409, 'desktop_budget_exhausted', 'Desktop budget is full'],
    [502, 'broker_create_uncertain', 'Result uncertain'],
    [503, '', 'Result uncertain'],
  ])('%i %s shows "%s" without raw Hub detail', async (status, code, heading) => {
    const { el } = await mount({ posts: [hubError(status, code)] });
    await reopen(el);
    el.createName = 'QA Box';
    await submit(el);
    const text = q(el, 'create-desktop-error')?.textContent ?? '';
    expect(text).toContain(heading);
    expect(text).not.toContain('broker-internal-7f3a');
    expect(text).not.toContain('Project is not eligible for Desktops');
  });

  it('a lost create reply is labelled uncertain', async () => {
    const { el } = await mount({
      posts: [
        () => {
          throw new TypeError('Failed to fetch');
        },
      ],
    });
    await reopen(el);
    el.createName = 'QA Box';
    await submit(el);
    expect(q(el, 'create-desktop-error')?.textContent).toContain('Result uncertain');
  });
});

describe('project desktops Delete outcomes', () => {
  const ROW = desktopRow('desk-1', 'Shared Desktop');
  const rowIds = (el: Internals): string[] =>
    Array.from(el.shadowRoot?.querySelectorAll('[data-testid="desktop-row"]') ?? []).map(
      (r) => r.getAttribute('data-desktop-id') ?? ''
    );
  const clickDelete = async (el: Internals): Promise<void> => {
    (q(el, 'desktop-row-delete') as HTMLElement).click();
    await vi.waitFor(() => expect(showToast).toHaveBeenCalled());
    await el.updateComplete;
  };
  const deleteReply =
    (body: Record<string, unknown>): Responder =>
    () =>
      json(200, body);

  it('a validated delete removes the row and makes no capacity claim', async () => {
    const { el, deleteUrls } = await mount({
      list: [ROW],
      deletes: [
        deleteReply({
          id: 'desk-1',
          status: 'deleted',
          capacity_released: true,
          already_deleted: false,
        }),
      ],
    });
    await clickDelete(el);
    expect(deleteUrls).toEqual(['/api/v1/desktops/desk-1']);
    expect(rowIds(el)).toEqual([]);
    const [msg] = lastToast();
    expect(msg).toBe('Deleted desktop "Shared Desktop".');
    expect(msg).not.toMatch(/capacity|released|freed/i);
  });

  it('an already-completed delete is announced as already deleted', async () => {
    const { el } = await mount({
      list: [ROW],
      deletes: [
        deleteReply({
          id: 'desk-1',
          status: 'deleted',
          capacity_released: false,
          already_deleted: true,
        }),
      ],
    });
    await clickDelete(el);
    expect(rowIds(el)).toEqual([]);
    expect(lastToast()[0]).toBe('Desktop "Shared Desktop" was already deleted.');
  });

  it.each([
    ['404 not_found', hubError(404, 'not_found')],
    ['404 with no body', (): Response => new Response('', { status: 404 })],
    ['410 gone', hubError(410, 'gone')],
  ])('a generic %s masks the row without claiming deletion or naming it', async (_label, reply) => {
    const { el, listCalls, setList } = await mount({ list: [ROW], deletes: [reply] });
    const before = listCalls();
    setList([]);
    await clickDelete(el);
    expect(rowIds(el)).toEqual([]);
    const [msg, variant] = lastToast();
    expect(msg).not.toMatch(/^Deleted|already deleted/);
    expect(msg).not.toContain('Shared Desktop');
    expect(variant).toBe('warning');
    // The Hub's list, not the status code, decides what is shown next.
    await vi.waitFor(() => expect(listCalls()).toBe(before + 1));
  });

  it('403 on Delete masks the row and offers no retry', async () => {
    const { el, setList } = await mount({
      list: [ROW],
      deletes: [hubError(403, 'owner_required')],
    });
    setList([]);
    await clickDelete(el);
    expect(rowIds(el)).toEqual([]);
    expect(lastToast()[0]).toBe('You no longer have access to this desktop.');
    expect(q(el, 'desktop-row-delete')).toBeNull();
  });

  it.each([
    [
      'mismatched success',
      deleteReply({
        id: 'desk-2',
        status: 'deleted',
        capacity_released: true,
        already_deleted: false,
      }),
      'could not be verified',
    ],
    [
      'malformed success',
      (): Response => new Response('<html>', { status: 200 }),
      'could not be verified',
    ],
    [
      'lost reply',
      (): Response => {
        throw new TypeError('Failed to fetch');
      },
      'was lost',
    ],
    ['pending cleanup', hubError(503, 'broker_teardown_failed'), 'cleanup is still pending'],
    [
      'unconfirmed absence',
      hubError(503, 'broker_absence_unconfirmed'),
      'cleanup is still pending',
    ],
  ])('%s keeps the row with an explicit Retry Delete', async (_label, reply, phrase) => {
    const { el } = await mount({ list: [ROW], deletes: [reply] });
    await clickDelete(el);
    expect(rowIds(el)).toEqual(['desk-1']);
    expect(q(el, 'desktop-row-delete-notice')?.textContent).toContain(phrase);
    expect(q(el, 'desktop-row-delete')?.textContent?.trim()).toBe('Retry Delete');
    const [msg] = lastToast();
    expect(msg).not.toMatch(/^Deleted|already deleted/);
    expect(msg).not.toMatch(/capacity|released|freed/i);
  });

  it('Retry Delete after pending cleanup targets the same desktop and finishes on a validated reply', async () => {
    const { el, deleteUrls } = await mount({
      list: [ROW],
      deletes: [
        hubError(503, 'broker_teardown_failed'),
        deleteReply({
          id: 'desk-1',
          status: 'deleted',
          capacity_released: true,
          already_deleted: false,
        }),
      ],
    });
    await clickDelete(el);
    vi.mocked(showToast).mockClear();
    await clickDelete(el);
    expect(deleteUrls).toEqual(['/api/v1/desktops/desk-1', '/api/v1/desktops/desk-1']);
    expect(rowIds(el)).toEqual([]);
    expect(lastToast()[0]).toBe('Deleted desktop "Shared Desktop".');
  });

  it('Retry Delete is offered only while the caller still holds Owner authority', async () => {
    const { el } = await mount({
      list: [ROW],
      deletes: [hubError(503, 'broker_teardown_failed')],
    });
    await clickDelete(el);
    expect(q(el, 'desktop-row-delete')?.textContent?.trim()).toBe('Retry Delete');

    el.pageData = pageDataFor('viewer-1');
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;
    expect(q(el, 'desktop-row-delete')).toBeNull();
  });
});
