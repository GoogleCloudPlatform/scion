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
 * The Chat retention panel of Admin > Server Config (hub.chat_retention):
 * shown only with the web flag on, revision-CAS saves, validation errors
 * from the form and from the hub, the run history and last preview, and
 * the confirmation before a save that deletes more.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { CHAT_RETENTION_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';

const apiFetch = vi.hoisted(() => vi.fn<(path: string, init?: RequestInit) => Promise<Response>>());

vi.mock('../../client/api.js', async () => {
  const actual = await vi.importActual<typeof import('../../client/api.js')>('../../client/api.js');
  return { apiErrorMessageFromBody: actual.apiErrorMessageFromBody, apiFetch };
});

const mod = await import('./admin-chat-retention.js');
const {
  buildRetentionPutBody,
  retentionSaveErrors,
  retentionWarning,
  lastPreviewSummary,
  backlogEstimate,
  needsPurgeConfirmation,
  previewMatchesSaved,
} = mod;
type Panel = import('./admin-chat-retention.js').ScionAdminChatRetention;
type Settings = import('./admin-chat-retention.js').ChatRetentionSettings;
type Run = import('./admin-chat-retention.js').ChatRetentionRun;

function run(over: Partial<Run> = {}): Run {
  return {
    id: 'r1',
    trigger: 'preview',
    dry_run: true,
    started_at: '2026-10-29T10:00:00Z',
    finished_at: '2026-10-29T10:14:00Z',
    status: 'ok',
    messages: 1200000,
    projects: 14,
    messages_retention_days: 365,
    deleted_conversation_grace_days: 30,
    ...over,
  };
}

function json(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
  } as unknown as Response;
}

function malformedJson(status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.reject(new SyntaxError('Unexpected token < in JSON')),
  } as unknown as Response;
}

function settings(over: Partial<Settings> = {}): Settings {
  return {
    enabled: false,
    messages_retention_days: null,
    deleted_conversation_grace_days: 30,
    sweep: { chunk_size: 200, pause_ms: 500, tick_budget_seconds: 30, tick_interval_minutes: 10 },
    last_applied_cutoff: null,
    revision: 3,
    ...over,
  };
}

const SWEEP = {
  chunk_size: '200',
  pause_ms: '500',
  tick_budget_seconds: '30',
  tick_interval_minutes: '10',
};

async function settle(): Promise<void> {
  for (let i = 0; i < 10; i++) await new Promise((resolve) => setTimeout(resolve, 0));
}

async function mount(): Promise<Panel> {
  const el = document.createElement('scion-admin-chat-retention');
  document.body.appendChild(el);
  await el.updateComplete;
  await settle();
  await el.updateComplete;
  return el;
}

function q<T extends Element = HTMLElement>(el: Panel, sel: string): T | null {
  return el.shadowRoot?.querySelector<T>(sel) ?? null;
}

function puts(): Array<Record<string, unknown>> {
  return apiFetch.mock.calls
    .filter(([, init]) => init?.method === 'PUT')
    .map(([, init]) => JSON.parse(init?.body as string) as Record<string, unknown>);
}

/** Type into an sl-input and let the panel re-render. */
async function type(el: Panel, sel: string, value: string): Promise<void> {
  const input = q<HTMLInputElement>(el, sel);
  if (!input) throw new Error(`no ${sel}`);
  input.value = value;
  input.dispatchEvent(new Event('sl-input'));
  await el.updateComplete;
}

async function save(el: Panel): Promise<void> {
  q(el, '.retention-save')?.click();
  await settle();
  await el.updateComplete;
}

describe('buildRetentionPutBody', () => {
  it('sends an empty window as an explicit null with the loaded revision', () => {
    expect(
      buildRetentionPutBody({ enabled: true, days: '', graceDays: '30', sweep: SWEEP }, 4)
    ).toEqual({
      ok: true,
      body: {
        enabled: true,
        messages_retention_days: null,
        deleted_conversation_grace_days: 30,
        sweep: {
          chunk_size: 200,
          pause_ms: 500,
          tick_budget_seconds: 30,
          tick_interval_minutes: 10,
        },
        expected_revision: 4,
      },
    });
  });

  it('accepts a window of at least 7 days', () => {
    const r = buildRetentionPutBody(
      { enabled: true, days: ' 30 ', graceDays: '30', sweep: SWEEP },
      1
    );
    expect(r.ok && r.body.messages_retention_days).toBe(30);
  });

  it.each(['6', '0', '-7', '7.5', 'abc', '36501'])('refuses a window of %j', (days) => {
    const r = buildRetentionPutBody({ enabled: true, days, graceDays: '30', sweep: SWEEP }, 1);
    expect(r.ok).toBe(false);
    expect(!r.ok && r.errors[0]).toContain('Retention window');
  });

  it('accepts a grace of at least 1 day', () => {
    const r = buildRetentionPutBody({ enabled: true, days: '', graceDays: '1', sweep: SWEEP }, 1);
    expect(r.ok && r.body.deleted_conversation_grace_days).toBe(1);
  });

  it.each(['', '0', '-1', '1.5', 'x', '36501'])('refuses a grace of %j', (graceDays) => {
    const r = buildRetentionPutBody({ enabled: true, days: '', graceDays, sweep: SWEEP }, 1);
    expect(r.ok).toBe(false);
    expect(!r.ok && r.errors).toEqual([
      'Deleted conversation grace must be a whole number of days from 1 to 36500.',
    ]);
  });

  it('refuses sweep tuning outside its bounds', () => {
    const r = buildRetentionPutBody(
      {
        enabled: false,
        days: '',
        graceDays: '30',
        sweep: { ...SWEEP, chunk_size: '10', pause_ms: '' },
      },
      1
    );
    expect(r.ok).toBe(false);
    expect(!r.ok && r.errors).toEqual([
      'Chunk size must be a whole number from 25 to 1000.',
      'Pause between chunks (ms) must be a whole number from 0 to 10000.',
    ]);
  });
});

describe('retentionWarning', () => {
  it('names the window and the grace', () => {
    expect(retentionWarning(30, 1)).toBe(
      'While enabled, messages older than 30 days are permanently deleted from this hub. ' +
        'Messages of conversations and topics deleted more than 1 day ago are permanently deleted.'
    );
  });

  it('says only deleted conversations are purged without a window', () => {
    expect(retentionWarning(null, 30)).toBe(
      'No retention window is set: only the messages of deleted conversations and topics are purged. ' +
        'Messages of conversations and topics deleted more than 30 days ago are permanently deleted.'
    );
  });
});

describe('retentionWarning with an invalid window', () => {
  it('leaves the window out and keeps the grace', () => {
    expect(retentionWarning('invalid', 30)).toBe(
      'Messages of conversations and topics deleted more than 30 days ago are permanently deleted.'
    );
  });

  it('says nothing when neither field is valid', () => {
    expect(retentionWarning('invalid', null)).toBe('');
  });
});

describe('lastPreviewSummary', () => {
  it('names the messages, projects, time and window', () => {
    const text = lastPreviewSummary(run());
    expect(text).toMatch(
      /^Last preview: 1,200,000 messages in 14 projects, .*2026.* \(a 365-day window\)\.$/
    );
  });

  it('covers no preview, one running, one failed and no window', () => {
    expect(lastPreviewSummary(null)).toBe('No preview has been run yet.');
    expect(lastPreviewSummary(run({ status: 'running', finished_at: null }))).toContain(
      'A preview is running'
    );
    expect(lastPreviewSummary(run({ status: 'failed', error: 'deadline' }))).toContain('failed');
    expect(
      lastPreviewSummary(run({ messages: 1, projects: 1, messages_retention_days: 0 }))
    ).toContain('1 message in 1 project');
    expect(lastPreviewSummary(run({ messages_retention_days: 0 }))).toContain(
      'no retention window'
    );
  });
});

describe('backlogEstimate', () => {
  it('is the preview minus what was purged since, never below zero', () => {
    expect(backlogEstimate(run({ messages: 1000 }), 300)).toBe(700);
    expect(backlogEstimate(run({ messages: 1000 }), 5000)).toBe(0);
    expect(backlogEstimate(run({ messages: 1000 }), undefined)).toBe(1000);
  });

  it('is null without a finished preview', () => {
    expect(backlogEstimate(null, 0)).toBeNull();
    expect(backlogEstimate(run({ status: 'running' }), 0)).toBeNull();
    expect(backlogEstimate(run({ status: 'failed' }), 0)).toBeNull();
  });
});

describe('previewMatchesSaved', () => {
  it('matches the same window and grace, with no window as 0', () => {
    const saved = { messages_retention_days: 365, deleted_conversation_grace_days: 30 };
    expect(previewMatchesSaved(run(), saved)).toBe(true);
    expect(previewMatchesSaved(run({ messages_retention_days: 30 }), saved)).toBe(false);
    expect(previewMatchesSaved(run({ deleted_conversation_grace_days: 7 }), saved)).toBe(false);
    expect(
      previewMatchesSaved(run({ messages_retention_days: 0 }), {
        messages_retention_days: null,
        deleted_conversation_grace_days: 30,
      })
    ).toBe(true);
  });
});

describe('needsPurgeConfirmation', () => {
  const on = { enabled: true, messages_retention_days: 90 };
  it.each([
    [
      'enabling',
      { enabled: false, messages_retention_days: null },
      { enabled: true, messages_retention_days: null },
      true,
    ],
    [
      'setting a first window',
      { enabled: true, messages_retention_days: null },
      { enabled: true, messages_retention_days: 30 },
      true,
    ],
    ['shortening', on, { enabled: true, messages_retention_days: 30 }, true],
    ['lengthening', on, { enabled: true, messages_retention_days: 365 }, false],
    ['the same window', on, { enabled: true, messages_retention_days: 90 }, false],
    ['removing the window', on, { enabled: true, messages_retention_days: null }, false],
    ['disabling', on, { enabled: false, messages_retention_days: 7 }, false],
    [
      'staying disabled',
      { enabled: false, messages_retention_days: null },
      { enabled: false, messages_retention_days: 7 },
      false,
    ],
  ])('%s: %s', (_name, saved, next, want) => {
    expect(needsPurgeConfirmation(saved, next)).toBe(want);
  });
});

describe('retentionSaveErrors', () => {
  it('lists the per-field errors of a validation_failed body', () => {
    expect(
      retentionSaveErrors(
        {
          error: 'validation_failed',
          errors: [{ Path: 'sweep/chunk_size', Message: 'must be >= 25' }, { Message: 'bad' }],
        },
        'fallback'
      )
    ).toEqual(['sweep/chunk_size: must be >= 25', 'bad']);
  });

  it('falls back to the error message, then the fallback', () => {
    expect(retentionSaveErrors({ error: { message: 'window too short' } }, 'fallback')).toEqual([
      'window too short',
    ]);
    expect(retentionSaveErrors(null, 'fallback')).toEqual(['fallback']);
  });
});

describe('scion-admin-chat-retention', () => {
  let current: Settings;
  let putResponse: () => Response;

  beforeEach(() => {
    current = settings();
    putResponse = () => json(current);
    apiFetch.mockReset();
    apiFetch.mockImplementation((_path, init) =>
      Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current))
    );
  });

  afterEach(() => {
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
  });

  it('renders nothing and calls no API with the web flag off', async () => {
    setFeatureFlag(CHAT_RETENTION_FLAG, false);
    const el = await mount();
    expect(q(el, '.chat-retention')).toBeNull();
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('loads when the flag turns on after mount', async () => {
    setFeatureFlag(CHAT_RETENTION_FLAG, false);
    const el = await mount();
    setFeatureFlag(CHAT_RETENTION_FLAG, true);
    await settle();
    await el.updateComplete;
    expect(apiFetch).toHaveBeenCalledWith('/api/v1/admin/chat-retention');
    expect(q(el, '.chat-retention')).not.toBeNull();
  });

  describe('with the flag on', () => {
    beforeEach(() => setFeatureFlag(CHAT_RETENTION_FLAG, true));

    it('shows the explanation, the loaded values and a collapsed Advanced area', async () => {
      current = settings({
        enabled: true,
        messages_retention_days: 30,
        last_applied_cutoff: '2026-07-31T00:00:00Z',
      });
      const el = await mount();

      const intro = q(el, '.intro')?.textContent ?? '';
      expect(intro).toContain('Nothing is deleted while the sweep is disabled');
      expect(q(el, '.grace-explanation')?.textContent?.replace(/\s+/g, ' ')).toContain(
        'With the sweep enabled and no retention window, only the messages of deleted conversations and topics are purged'
      );
      expect(q<HTMLInputElement>(el, '.retention-grace-days')?.value).toBe('30');
      expect(intro).toContain('permanent');
      expect(intro).toContain('database backup');
      expect(intro).toContain('all chat messages on this hub');
      expect(q(el, '.retention-enabled')?.hasAttribute('checked')).toBe(true);
      expect(q<HTMLInputElement>(el, '.retention-days')?.value).toBe('30');
      expect(q(el, '.last-applied-cutoff')?.textContent).toContain('2026');
      expect(q<HTMLDetailsElement>(el, 'details.advanced')?.open).toBe(false);
      expect(el.shadowRoot?.querySelectorAll('.sweep-input').length).toBe(4);
      expect(q(el, '.delete-warning')?.textContent).toContain(
        'While enabled, messages older than 30 days are permanently deleted from this hub.'
      );
    });

    it('saves with expected_revision and shows the saved values', async () => {
      const el = await mount();
      await type(el, '.retention-days', '');
      await type(el, '.sweep-input[data-key="chunk_size"]', '100');
      putResponse = () =>
        json(settings({ revision: 4, sweep: { ...current.sweep, chunk_size: 100 } }));
      await save(el);

      expect(puts()).toEqual([
        {
          enabled: false,
          messages_retention_days: null,
          deleted_conversation_grace_days: 30,
          sweep: {
            chunk_size: 100,
            pause_ms: 500,
            tick_budget_seconds: 30,
            tick_interval_minutes: 10,
          },
          expected_revision: 3,
        },
      ]);
      expect(q(el, '.status-message.success')?.textContent).toContain('saved');
      expect(q(el, '.meta')?.textContent).toContain('Revision: 4');
    });

    it('warns that only deleted conversations are purged when enabled without a window', async () => {
      current = settings({ enabled: true, deleted_conversation_grace_days: 14 });
      const el = await mount();
      expect(q(el, '.delete-warning')?.textContent).toContain(
        'No retention window is set: only the messages of deleted conversations and topics are purged.'
      );
      expect(q(el, '.delete-warning')?.textContent).toContain('deleted more than 14 days ago');
    });

    it('does not describe a window the field does not hold', async () => {
      current = settings({ enabled: true, messages_retention_days: 30 });
      const el = await mount();
      for (const typed of ['abc', '3']) {
        await type(el, '.retention-days', typed);
        const text = q(el, '.delete-warning')?.textContent ?? '';
        expect(text).not.toContain('No retention window is set');
        expect(text).not.toContain('messages older than');
        expect(text).toContain('deleted more than 30 days ago');
      }
      await type(el, '.retention-grace-days', 'x');
      expect(q(el, '.delete-warning')).toBeNull();
      expect(q(el, '.invalid-form')?.textContent).toContain('nothing is saved until then');
      expect(q(el, '.retention-save')?.hasAttribute('disabled')).toBe(true);
      await type(el, '.retention-grace-days', '30');
      expect(q(el, '.invalid-form')).toBeNull();
      expect(q(el, '.retention-save')?.hasAttribute('disabled')).toBe(false);
    });

    it('saves a changed grace', async () => {
      const el = await mount();
      await type(el, '.retention-grace-days', '7');
      putResponse = () => json(settings({ revision: 4, deleted_conversation_grace_days: 7 }));
      await save(el);

      expect(puts()[0]).toMatchObject({ deleted_conversation_grace_days: 7, expected_revision: 3 });
      expect(q<HTMLInputElement>(el, '.retention-grace-days')?.value).toBe('7');
    });

    it('does not send a window shorter than 7 days', async () => {
      const el = await mount();
      await type(el, '.retention-days', '3');
      await save(el);

      expect(puts()).toEqual([]);
      expect(q(el, '.save-errors')?.textContent).toContain('from 7 to 36500');
    });

    it('shows the hub’s validation errors', async () => {
      const el = await mount();
      putResponse = () =>
        json(
          {
            error: 'validation_failed',
            errors: [{ Path: 'sweep/pause_ms', Message: 'must be <= 10000' }],
          },
          400
        );
      await save(el);

      expect(q(el, '.save-errors')?.textContent).toContain('sweep/pause_ms: must be <= 10000');
    });

    it('reloads the current values on a revision conflict', async () => {
      const el = await mount();
      await type(el, '.retention-days', '30');
      putResponse = () => {
        current = settings({ revision: 9, messages_retention_days: 90 });
        return json({ error: { code: 'revision_conflict', message: 'conflict' } }, 409);
      };
      await save(el);

      expect(q(el, '.save-errors')?.textContent).toContain('changed by another administrator');
      expect(q<HTMLInputElement>(el, '.retention-days')?.value).toBe('90');
      expect(q(el, '.meta')?.textContent).toContain('Revision: 9');
    });

    it('lists the runs, the last preview and the backlog estimate', async () => {
      current = settings({
        enabled: true,
        messages_retention_days: 365,
        runs: [
          run({ id: 'm', trigger: 'manual', dry_run: false, messages: 40, projects: 2 }),
          run({ id: 'p' }),
          run({
            id: 's',
            trigger: 'sweep',
            dry_run: false,
            status: 'partial',
            finished_at: null,
            messages: 0,
            projects: 0,
          }),
        ],
        last_preview: run({ messages: 1000 }),
        purged_since_preview: 250,
      });
      const el = await mount();

      expect(q(el, '.last-preview')?.textContent).toContain(
        'Last preview: 1,000 messages in 14 projects'
      );
      expect(q(el, '.backlog')?.textContent?.replace(/\s+/g, ' ')).toContain(
        'Backlog draining: about 750 messages left to delete'
      );
      const rows = Array.from(el.shadowRoot?.querySelectorAll('tr.run') ?? []);
      expect(rows.map((r) => r.getAttribute('data-trigger'))).toEqual([
        'manual',
        'preview',
        'sweep',
      ]);
      expect(rows[0]?.textContent?.replace(/\s+/g, ' ')).toContain('40 messages in 2 projects');
      expect(rows[1]?.textContent?.replace(/\s+/g, ' ')).toContain('Preview (dry run)');
      expect(rows[1]?.textContent?.replace(/\s+/g, ' ')).toContain(
        'would delete 1,200,000 messages'
      );
      expect(rows[2]?.textContent).toContain('In progress');
    });

    it('shows no backlog estimate for a preview of another window, and says why', async () => {
      current = settings({
        enabled: true,
        messages_retention_days: 365,
        last_preview: run({ messages: 1000, messages_retention_days: 30 }),
        purged_since_preview: 250,
      });
      const el = await mount();
      expect(q(el, '.backlog')).toBeNull();
      expect(q(el, '.backlog-mismatch')?.textContent?.replace(/\s+/g, ' ')).toContain(
        'The last preview was for a different window or grace than the saved settings'
      );
    });

    it('shows no backlog while disabled, and says when nothing has run', async () => {
      current = settings({ runs: [], last_preview: null });
      const el = await mount();
      expect(q(el, '.backlog')).toBeNull();
      expect(q(el, '.no-runs')).not.toBeNull();
      expect(q(el, '.last-preview')?.textContent).toContain('No preview has been run yet.');
    });

    it('asks for confirmation with the last preview before enabling, and saves only on confirm', async () => {
      current = settings({ last_preview: run({ messages: 1000, messages_retention_days: 365 }) });
      const el = await mount();
      const sw = q<HTMLInputElement>(el, '.retention-enabled');
      if (sw) sw.checked = true;
      sw?.dispatchEvent(new Event('sl-change'));
      await el.updateComplete;
      await type(el, '.retention-days', '365');
      await save(el);

      const dialog = q(el, '.confirm-dialog');
      expect(dialog?.hasAttribute('open')).toBe(true);
      expect(q(el, '.confirm-preview')?.textContent).toContain(
        'Last preview: 1,000 messages in 14 projects'
      );
      expect(q(el, '.confirm-change')?.textContent).toContain('Enabling the retention sweep');
      expect(q(el, '.confirm-mismatch')).toBeNull();
      expect(puts()).toEqual([]);

      q(el, '.confirm-cancel')?.click();
      await el.updateComplete;
      expect(q(el, '.confirm-dialog')?.hasAttribute('open')).toBe(false);
      expect(puts()).toEqual([]);

      await save(el);
      putResponse = () =>
        json(settings({ enabled: true, messages_retention_days: 365, revision: 4 }));
      q(el, '.confirm-save')?.click();
      await settle();
      await el.updateComplete;
      expect(puts()).toEqual([
        expect.objectContaining({ enabled: true, messages_retention_days: 365 }),
      ]);
      expect(q(el, '.confirm-dialog')?.hasAttribute('open')).toBe(false);
    });

    it('asks before shortening the window, says when the preview was for another window, and never counts', async () => {
      current = settings({
        enabled: true,
        messages_retention_days: 365,
        last_preview: run({ messages_retention_days: 365 }),
      });
      const el = await mount();
      const calls = apiFetch.mock.calls.length;
      await type(el, '.retention-days', '30');
      await save(el);

      expect(q(el, '.confirm-dialog')?.hasAttribute('open')).toBe(true);
      expect(q(el, '.confirm-change')?.textContent).toContain(
        'Shortening the retention window to 30 days'
      );
      expect(q(el, '.confirm-mismatch')).not.toBeNull();
      expect(apiFetch.mock.calls.length).toBe(calls);
    });

    it('saves a longer window without asking', async () => {
      current = settings({ enabled: true, messages_retention_days: 30 });
      const el = await mount();
      await type(el, '.retention-days', '90');
      await save(el);
      expect(q(el, '.confirm-dialog')?.hasAttribute('open')).toBe(false);
      expect(puts()).toEqual([expect.objectContaining({ messages_retention_days: 90 })]);
    });

    it('starts a preview of the window in the form', async () => {
      const el = await mount();
      apiFetch.mockImplementation((path, init) => {
        if (path.endsWith('/chat-retention-preview/run')) {
          return Promise.resolve(json({ runId: 'run-9', status: 'running' }));
        }
        if (path.includes('/runs/')) return Promise.resolve(json({ status: 'running' }));
        return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
      });
      await type(el, '.retention-days', '180');
      q(el, '.run-preview')?.click();
      await settle();
      await el.updateComplete;

      const post = apiFetch.mock.calls.find(([path]) =>
        path.endsWith('/chat-retention-preview/run')
      );
      expect(post?.[1]?.method).toBe('POST');
      expect(JSON.parse(post?.[1]?.body as string)).toEqual({
        params: { messages_retention_days: '180' },
      });
      expect(q(el, '.run-preview')?.hasAttribute('disabled')).toBe(true);
      el.remove(); // stops the status check
    });

    it.each(['abc', '3', '36501'])(
      'reports an invalid window %s and starts no preview',
      async (value) => {
        const el = await mount();
        await type(el, '.retention-days', value);
        q(el, '.run-preview')?.click();
        await settle();
        await el.updateComplete;

        expect(
          apiFetch.mock.calls.filter(([path]) => path.endsWith('/chat-retention-preview/run'))
        ).toEqual([]);
        expect(q(el, '.preview-error')?.textContent).toContain(
          'The retention window must be a whole number of days from 7 to 36500.'
        );
      }
    );

    it('starts a preview of the saved settings when the window is empty', async () => {
      const el = await mount();
      apiFetch.mockImplementation((path, init) => {
        if (path.endsWith('/chat-retention-preview/run')) {
          return Promise.resolve(json({ runId: 'run-9', status: 'running' }));
        }
        if (path.includes('/runs/')) return Promise.resolve(json({ status: 'running' }));
        return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
      });
      await type(el, '.retention-days', '');
      q(el, '.run-preview')?.click();
      await settle();
      await el.updateComplete;

      const post = apiFetch.mock.calls.find(([path]) =>
        path.endsWith('/chat-retention-preview/run')
      );
      expect(post?.[1]?.method).toBe('POST');
      expect(JSON.parse(post?.[1]?.body as string)).toEqual({ params: {} });
      expect(q(el, '.preview-error')).toBeNull();
      el.remove(); // stops the status check
    });

    it('shows why a preview could not start', async () => {
      const el = await mount();
      apiFetch.mockImplementation((path) =>
        Promise.resolve(
          path.endsWith('/run')
            ? json({ error: { code: 'not_found', message: 'Operation not found' } }, 404)
            : json(current)
        )
      );
      q(el, '.run-preview')?.click();
      await settle();
      await el.updateComplete;
      expect(q(el, '.preview-error')?.textContent).toContain('Operation not found');
    });

    it('says the experiment is off when the hub answers 404', async () => {
      apiFetch.mockImplementation(() => Promise.resolve(json({}, 404)));
      const el = await mount();

      expect(q(el, '.unavailable')?.textContent).toContain('hub.chat_retention is off');
      expect(q(el, '.retention-save')).toBeNull();
    });

    it('disables Run now while chat retention is disabled and enables it when enabled', async () => {
      current = settings({ enabled: false });
      const el = await mount();
      expect(q(el, '.run-manual')?.hasAttribute('disabled')).toBe(true);
      el.remove();

      current = settings({ enabled: true });
      const el2 = await mount();
      expect(q(el2, '.run-manual')?.hasAttribute('disabled')).toBe(false);
    });

    it('asks for confirmation before running chat-retention-run, and Cancel posts nothing', async () => {
      current = settings({ enabled: true, messages_retention_days: 90 });
      const el = await mount();

      q(el, '.run-manual')?.click();
      await el.updateComplete;

      expect(q(el, '.manual-run-dialog')?.hasAttribute('open')).toBe(true);
      expect(
        apiFetch.mock.calls.filter(([path]) => path.endsWith('/chat-retention-run/run'))
      ).toEqual([]);

      q(el, '.manual-run-cancel')?.click();
      await el.updateComplete;
      expect(q(el, '.manual-run-dialog')?.hasAttribute('open')).toBe(false);
      expect(
        apiFetch.mock.calls.filter(([path]) => path.endsWith('/chat-retention-run/run'))
      ).toEqual([]);
    });

    it('starts chat-retention-run on confirmation and disables buttons while running', async () => {
      current = settings({ enabled: true, messages_retention_days: 90 });
      const el = await mount();
      apiFetch.mockImplementation((path, init) => {
        if (path.endsWith('/chat-retention-run/run')) {
          return Promise.resolve(json({ runId: 'run-42', status: 'running' }));
        }
        if (path.includes('/runs/')) return Promise.resolve(json({ status: 'running' }));
        return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
      });

      q(el, '.run-manual')?.click();
      await el.updateComplete;
      q(el, '.manual-run-confirm')?.click();
      await settle();
      await el.updateComplete;

      const post = apiFetch.mock.calls.find(([path]) => path.endsWith('/chat-retention-run/run'));
      expect(post?.[1]?.method).toBe('POST');
      expect(JSON.parse(post?.[1]?.body as string)).toEqual({ params: {} });
      expect(q(el, '.manual-run-dialog')?.hasAttribute('open')).toBe(false);
      expect(q(el, '.run-manual')?.hasAttribute('disabled')).toBe(true);
      expect(q(el, '.run-preview')?.hasAttribute('disabled')).toBe(true);
      el.remove();
    });

    it('shows why a manual chat retention run could not start', async () => {
      current = settings({ enabled: true });
      const el = await mount();
      apiFetch.mockImplementation((path) =>
        Promise.resolve(
          path.endsWith('/chat-retention-run/run')
            ? json(
                {
                  error: {
                    code: 'chat_retention_disabled',
                    message: 'Chat retention is disabled',
                  },
                },
                409
              )
            : json(current)
        )
      );

      q(el, '.run-manual')?.click();
      await el.updateComplete;
      q(el, '.manual-run-confirm')?.click();
      await settle();
      await el.updateComplete;

      expect(q(el, '.manual-run-error')?.textContent).toContain('Chat retention is disabled');
    });

    it('surfaces the result.error failure reason when a polled manual run fails asynchronously', async () => {
      vi.useFakeTimers();
      try {
        current = settings({ enabled: true, messages_retention_days: 90 });
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-run/run')) {
            return Promise.resolve(json({ runId: 'run-fail', status: 'running' }));
          }
          if (path.includes('/runs/run-fail')) {
            return Promise.resolve(
              json({
                id: 'run-fail',
                operationKey: 'chat-retention-run',
                status: 'failed',
                startedAt: '2026-12-06T12:00:00Z',
                completedAt: '2026-12-06T12:00:05Z',
                result: JSON.stringify({
                  error: 'chat retention lock timed out',
                }),
                log: 'Waiting for the running chat retention sweep to finish\n',
              })
            );
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-manual')?.click();
        await el.updateComplete;
        q(el, '.manual-run-confirm')?.click();
        await vi.advanceTimersByTimeAsync(2100);
        await el.updateComplete;

        expect(q(el, '.manual-run-error')?.textContent).toContain('chat retention lock timed out');
        expect(q(el, '.manual-run-error')?.textContent).not.toContain('Chat retention run failed.');
        expect(q(el, '.manual-run-error')?.textContent).not.toContain('Waiting for the running');
        expect(q(el, '.run-manual')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('stops polling preview with an error after 5 consecutive non-2xx responses', async () => {
      vi.useFakeTimers();
      try {
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-preview/run')) {
            return Promise.resolve(json({ runId: 'prev-500', status: 'running' }));
          }
          if (path.includes('/runs/prev-500')) {
            pollCalls++;
            return Promise.resolve(json({ error: 'internal' }, 500));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-preview')?.click();
        await vi.advanceTimersByTimeAsync(16000);
        await el.updateComplete;

        expect(pollCalls).toBe(5);
        expect(q(el, '.preview-error')?.textContent).toContain(
          'Failed to check preview status (HTTP 500).'
        );
        expect(q(el, '.run-preview')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('stops polling preview with an error after 5 consecutive network errors', async () => {
      vi.useFakeTimers();
      try {
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-preview/run')) {
            return Promise.resolve(json({ runId: 'prev-net', status: 'running' }));
          }
          if (path.includes('/runs/prev-net')) {
            pollCalls++;
            return Promise.reject(new TypeError('network down'));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-preview')?.click();
        await vi.advanceTimersByTimeAsync(16000);
        await el.updateComplete;

        expect(pollCalls).toBe(5);
        expect(q(el, '.preview-error')?.textContent).toContain(
          'Lost contact while checking preview status.'
        );
        expect(q(el, '.run-preview')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('resets preview consecutive error count on a successful poll between failures', async () => {
      vi.useFakeTimers();
      try {
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-preview/run')) {
            return Promise.resolve(json({ runId: 'prev-reset', status: 'running' }));
          }
          if (path.includes('/runs/prev-reset')) {
            pollCalls++;
            if (pollCalls <= 4) return Promise.resolve(json({ error: 'err' }, 502));
            if (pollCalls === 5) return Promise.resolve(json({ status: 'running' }));
            if (pollCalls <= 9) return Promise.resolve(json({ error: 'err' }, 502));
            return Promise.resolve(json({ status: 'ok' }));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-preview')?.click();
        await vi.advanceTimersByTimeAsync(24000);
        await el.updateComplete;

        expect(pollCalls).toBe(10);
        expect(q(el, '.preview-error')).toBeNull();
        expect(q(el, '.run-preview')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('recovers preview polling after a single transient failure', async () => {
      vi.useFakeTimers();
      try {
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-preview/run')) {
            return Promise.resolve(json({ runId: 'prev-transient', status: 'running' }));
          }
          if (path.includes('/runs/prev-transient')) {
            pollCalls++;
            if (pollCalls === 1) return Promise.resolve(json({ error: 'transient' }, 503));
            return Promise.resolve(json({ status: 'ok' }));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-preview')?.click();
        await vi.advanceTimersByTimeAsync(6000);
        await el.updateComplete;

        expect(pollCalls).toBe(2);
        expect(q(el, '.preview-error')).toBeNull();
        expect(q(el, '.run-preview')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('stops polling manual run with an error after 5 consecutive non-2xx responses', async () => {
      vi.useFakeTimers();
      try {
        current = settings({ enabled: true, messages_retention_days: 90 });
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-run/run')) {
            return Promise.resolve(json({ runId: 'run-503', status: 'running' }));
          }
          if (path.includes('/runs/run-503')) {
            pollCalls++;
            return Promise.resolve(json({ error: 'unavailable' }, 503));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-manual')?.click();
        await el.updateComplete;
        q(el, '.manual-run-confirm')?.click();
        await vi.advanceTimersByTimeAsync(16000);
        await el.updateComplete;

        expect(pollCalls).toBe(5);
        expect(q(el, '.manual-run-error')?.textContent).toContain(
          'Failed to check chat retention run status (HTTP 503).'
        );
        expect(q(el, '.run-manual')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('stops polling manual run with an error after 5 consecutive network errors', async () => {
      vi.useFakeTimers();
      try {
        current = settings({ enabled: true, messages_retention_days: 90 });
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-run/run')) {
            return Promise.resolve(json({ runId: 'run-net', status: 'running' }));
          }
          if (path.includes('/runs/run-net')) {
            pollCalls++;
            return Promise.reject(new TypeError('network down'));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-manual')?.click();
        await el.updateComplete;
        q(el, '.manual-run-confirm')?.click();
        await vi.advanceTimersByTimeAsync(16000);
        await el.updateComplete;

        expect(pollCalls).toBe(5);
        expect(q(el, '.manual-run-error')?.textContent).toContain(
          'Lost contact while checking chat retention run status.'
        );
        expect(q(el, '.run-manual')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('resets manual run consecutive error count on a successful poll between failures', async () => {
      vi.useFakeTimers();
      try {
        current = settings({ enabled: true, messages_retention_days: 90 });
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-run/run')) {
            return Promise.resolve(json({ runId: 'run-reset', status: 'running' }));
          }
          if (path.includes('/runs/run-reset')) {
            pollCalls++;
            if (pollCalls <= 4) return Promise.resolve(json({ error: 'err' }, 500));
            if (pollCalls === 5) return Promise.resolve(json({ status: 'running' }));
            if (pollCalls <= 9) return Promise.resolve(json({ error: 'err' }, 500));
            return Promise.resolve(json({ status: 'ok' }));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-manual')?.click();
        await el.updateComplete;
        q(el, '.manual-run-confirm')?.click();
        await vi.advanceTimersByTimeAsync(24000);
        await el.updateComplete;

        expect(pollCalls).toBe(10);
        expect(q(el, '.manual-run-error')).toBeNull();
        expect(q(el, '.run-manual')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('recovers manual run polling after a single transient failure', async () => {
      vi.useFakeTimers();
      try {
        current = settings({ enabled: true, messages_retention_days: 90 });
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-run/run')) {
            return Promise.resolve(json({ runId: 'run-transient', status: 'running' }));
          }
          if (path.includes('/runs/run-transient')) {
            pollCalls++;
            if (pollCalls === 1) return Promise.reject(new TypeError('transient'));
            return Promise.resolve(json({ status: 'ok' }));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-manual')?.click();
        await el.updateComplete;
        q(el, '.manual-run-confirm')?.click();
        await vi.advanceTimersByTimeAsync(6000);
        await el.updateComplete;

        expect(pollCalls).toBe(2);
        expect(q(el, '.manual-run-error')).toBeNull();
        expect(q(el, '.run-manual')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('surfaces an asynchronous preview failure in preview-error as well as the runs table', async () => {
      vi.useFakeTimers();
      try {
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollFinished = false;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-preview/run')) {
            return Promise.resolve(json({ runId: 'prev-fail', status: 'running' }));
          }
          if (path.includes('/runs/prev-fail')) {
            pollFinished = true;
            return Promise.resolve(
              json({
                id: 'prev-fail',
                operationKey: 'chat-retention-preview',
                status: 'failed',
                startedAt: '2026-12-06T12:00:00Z',
                completedAt: '2026-12-06T12:00:05Z',
                result: JSON.stringify({
                  error: 'preview query timed out',
                }),
                log: 'Counting eligible messages\n',
              })
            );
          }
          if (path === '/api/v1/admin/chat-retention' && pollFinished) {
            return Promise.resolve(
              json(
                settings({
                  runs: [
                    run({
                      id: 'prev-fail',
                      status: 'failed',
                      error: 'preview query timed out',
                    }),
                  ],
                  last_preview: run({
                    id: 'prev-fail',
                    status: 'failed',
                    error: 'preview query timed out',
                  }),
                })
              )
            );
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-preview')?.click();
        await vi.advanceTimersByTimeAsync(2100);
        await el.updateComplete;

        expect(q(el, '.preview-error')?.textContent).toContain('preview query timed out');
        expect(q(el, '.preview-error')?.textContent).not.toContain('Counting eligible messages');
        expect(q(el, '.run-status')?.textContent?.trim()).toBe('Failed');
        expect(q(el, '.run-preview')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('stops polling preview with an error after 5 consecutive malformed 2xx responses', async () => {
      vi.useFakeTimers();
      try {
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-preview/run')) {
            return Promise.resolve(json({ runId: 'prev-bad-json', status: 'running' }));
          }
          if (path.includes('/runs/prev-bad-json')) {
            pollCalls++;
            return Promise.resolve(malformedJson(200));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-preview')?.click();
        await vi.advanceTimersByTimeAsync(16000);
        await el.updateComplete;

        expect(pollCalls).toBe(5);
        expect(q(el, '.preview-error')?.textContent).toContain(
          'Failed to check preview status (invalid response).'
        );
        expect(q(el, '.run-preview')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });

    it('recovers preview polling after a transient malformed 2xx response', async () => {
      vi.useFakeTimers();
      try {
        const el = document.createElement('scion-admin-chat-retention') as Panel;
        document.body.appendChild(el);
        await vi.advanceTimersByTimeAsync(10);
        await el.updateComplete;

        let pollCalls = 0;
        apiFetch.mockImplementation((path, init) => {
          if (path.endsWith('/chat-retention-preview/run')) {
            return Promise.resolve(json({ runId: 'prev-bad-once', status: 'running' }));
          }
          if (path.includes('/runs/prev-bad-once')) {
            pollCalls++;
            if (pollCalls === 1) return Promise.resolve(malformedJson(200));
            return Promise.resolve(json({ status: 'ok' }));
          }
          return Promise.resolve(init?.method === 'PUT' ? putResponse() : json(current));
        });

        q(el, '.run-preview')?.click();
        await vi.advanceTimersByTimeAsync(6000);
        await el.updateComplete;

        expect(pollCalls).toBe(2);
        expect(q(el, '.preview-error')).toBeNull();
        expect(q(el, '.run-preview')?.hasAttribute('disabled')).toBe(false);
        el.remove();
      } finally {
        vi.useRealTimers();
      }
    });
  });
});
