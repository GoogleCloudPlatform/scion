import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import { clearAdminStatus } from '../../client/admin-status.js';
import type { ScionAdminIntegrationsChat } from './admin-integrations-chat.js';
import { integrationSettingsPayload } from './admin-integrations.js';

// ── Mock data builders ──

function makeIntegrationList(): Array<Record<string, unknown>> {
  return [
    {
      name: 'discord',
      platform: 'discord',
      self_managed: false,
      has_secrets: { bot_token: true },
      status: { connected: true, version: '0.1.0' },
    },
  ];
}

function makeDiscordDetail(settingsOverride?: Record<string, string>): Record<string, unknown> {
  return {
    name: 'discord',
    platform: 'discord',
    self_managed: false,
    settings: { application_id: '123456789', guild_ids: '', ...settingsOverride },
    has_secrets: { bot_token: true },
    status: { connected: true, version: '0.1.0' },
  };
}

function createFetchHandler(
  detailResponse: Record<string, unknown>,
  opts?: {
    putHandler?: (body: Record<string, unknown>) => {
      status: number;
      body: Record<string, unknown>;
    };
  }
) {
  return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;

    if (init?.method === 'PUT' && opts?.putHandler) {
      const reqBody = JSON.parse(init.body as string);
      const result = opts.putHandler(reqBody);
      return Promise.resolve(
        new Response(JSON.stringify(result.body), {
          status: result.status,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    // Detail endpoint — /api/v1/admin/integrations/discord
    if (path.match(/\/api\/v1\/admin\/integrations\/[^/]+$/) && !path.includes('/available')) {
      return Promise.resolve(
        new Response(JSON.stringify(detailResponse), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    // List endpoint
    if (path.includes('/api/v1/admin/integrations/available')) {
      return Promise.resolve(
        new Response(JSON.stringify([]), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    if (path.includes('/api/v1/admin/integrations')) {
      return Promise.resolve(
        new Response(JSON.stringify(makeIntegrationList()), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    return Promise.resolve(
      new Response(JSON.stringify({}), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
  };
}

async function createComponent(
  fetchHandler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>
) {
  // Simulate being on the Discord detail page.
  Object.defineProperty(window, 'location', {
    value: { pathname: '/admin/integrations/discord' },
    writable: true,
  });

  vi.stubGlobal('fetch', vi.fn(fetchHandler));
  const el = document.createElement('scion-admin-integrations-chat') as InstanceType<
    typeof ScionAdminIntegrationsChat
  >;
  document.body.appendChild(el);
  await el.updateComplete;
  // Allow async loadDetail to complete.
  await new Promise((resolve) => setTimeout(resolve, 200));
  await el.updateComplete;
  return el;
}

function shadowText(el: HTMLElement): string {
  return el.shadowRoot?.textContent ?? '';
}

function queryAll(el: HTMLElement, selector: string): Element[] {
  return Array.from(el.shadowRoot?.querySelectorAll(selector) ?? []);
}

// ── Tests ──

describe('scion-page-admin-integrations — Discord guild_ids', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler(makeDiscordDetail())));
    Object.defineProperty(window, 'location', {
      value: { pathname: '/admin/integrations/discord' },
      writable: true,
    });
    await import('./admin-integrations-chat.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  // ── Rendering ──

  it('renders guild_ids field with correct label', async () => {
    element = await createComponent(createFetchHandler(makeDiscordDetail()));
    const text = shadowText(element);
    expect(text).toContain('Allowed Guild IDs');
  });

  it('renders guild_ids field description', async () => {
    element = await createComponent(createFetchHandler(makeDiscordDetail()));
    const hints = queryAll(element, '.hint');
    const hintTexts = hints.map((h) => h.textContent ?? '');
    expect(hintTexts.some((t) => t.includes('Comma-separated Discord server IDs'))).toBe(true);
  });

  it('renders guild_ids placeholder for empty value', async () => {
    element = await createComponent(createFetchHandler(makeDiscordDetail()));

    const inputs = queryAll(element, 'sl-input');
    const guildInput = inputs.find((input) => {
      const placeholder = input.getAttribute('placeholder');
      return placeholder?.includes('Global');
    });
    expect(guildInput).not.toBeNull();
  });

  it('displays existing guild_ids value', async () => {
    element = await createComponent(
      createFetchHandler(makeDiscordDetail({ guild_ids: '111,222,333' }))
    );

    const inputs = queryAll(element, 'sl-input') as HTMLInputElement[];
    const guildInput = inputs.find((input) => (input as any).value === '111,222,333');
    expect(guildInput).toBeDefined();
  });

  it('also renders application_id field alongside guild_ids', async () => {
    element = await createComponent(createFetchHandler(makeDiscordDetail()));
    const text = shadowText(element);
    expect(text).toContain('Application ID');
    expect(text).toContain('Allowed Guild IDs');
  });

  // ── Form submission ──

  it('includes an edited guild_ids in PUT payload, and only the changed key', async () => {
    let capturedPayload: Record<string, unknown> | null = null;

    element = await createComponent(
      createFetchHandler(makeDiscordDetail({ guild_ids: '111,222' }), {
        putHandler: (body) => {
          capturedPayload = body;
          return { status: 200, body: {} };
        },
      })
    );

    const guildInput = queryAll(element, 'sl-input').find(
      (input) => (input as any).value === '111,222'
    ) as HTMLElement & { value: string };
    guildInput.value = '111,222,333';
    guildInput.dispatchEvent(new Event('sl-change'));
    await (element as any).updateComplete;

    // Click save button
    const buttons = queryAll(element, 'sl-button[variant="primary"]');
    const saveBtn = buttons.find((b) => b.textContent?.trim().includes('Save'));
    expect(saveBtn).not.toBeNull();
    (saveBtn as HTMLElement).click();
    await new Promise((resolve) => setTimeout(resolve, 300));

    expect(capturedPayload).not.toBeNull();
    expect(capturedPayload!.settings).toEqual({ guild_ids: '111,222,333' });
  });

  it('sends null for a cleared stored guild_ids, so the stored key is deleted (global mode)', async () => {
    let capturedPayload: Record<string, unknown> | null = null;

    element = await createComponent(
      createFetchHandler(makeDiscordDetail({ guild_ids: '111' }), {
        putHandler: (body) => {
          capturedPayload = body;
          return { status: 200, body: {} };
        },
      })
    );

    const guildInput = queryAll(element, 'sl-input').find(
      (input) => (input as any).value === '111'
    ) as HTMLElement & { value: string };
    guildInput.value = '';
    guildInput.dispatchEvent(new Event('sl-change'));
    await (element as any).updateComplete;

    const buttons = queryAll(element, 'sl-button[variant="primary"]');
    const saveBtn = buttons.find((b) => b.textContent?.trim().includes('Save'));
    (saveBtn as HTMLElement).click();
    await new Promise((resolve) => setTimeout(resolve, 300));

    expect(capturedPayload).not.toBeNull();
    expect(capturedPayload!.settings).toEqual({ guild_ids: null });
  });
});

describe('scion-page-admin-integrations — structured save errors (ptone/scion#3923)', () => {
  let element: HTMLElement | null = null;

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  /** Answers the config PUT with `put` and counts detail GETs. */
  function handler(
    put: Response | (() => Response),
    detail: Record<string, unknown> = makeDiscordDetail()
  ) {
    const base = createFetchHandler(detail);
    const counts = { detailGets: 0 };
    const puts: Record<string, unknown>[] = [];
    const fetchFn = (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'PUT' && path.endsWith('/config')) {
        puts.push(JSON.parse(init.body as string));
        return Promise.resolve(typeof put === 'function' ? put() : put);
      }
      if (/\/api\/v1\/admin\/integrations\/discord$/.test(path)) counts.detailGets++;
      return base(url, init);
    };
    return { fetchFn, counts, puts };
  }

  function jsonResponse(body: unknown, status: number): Response {
    return new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    });
  }

  async function clickSave(el: HTMLElement): Promise<void> {
    const btn = queryAll(el, 'sl-button').find(
      (b) => b.textContent?.trim() === 'Save Configuration'
    );
    (btn as HTMLElement).click();
    await new Promise((resolve) => setTimeout(resolve, 200));
    await (el as any).updateComplete;
  }

  function text(el: Element | null | undefined): string {
    return (el?.textContent ?? '').replace(/\s+/g, ' ').trim();
  }

  function q(el: HTMLElement, selector: string): Element | null {
    return el.shadowRoot?.querySelector(selector) ?? null;
  }

  it('a validation error naming a setting shows inline at that field and in the section summary', async () => {
    const { fetchFn } = handler(
      jsonResponse(
        {
          error: 'validation_failed',
          errors: {
            settings: [{ Path: 'application_id', Message: 'must be numeric' }],
            secrets: [{ path: 'bot_token', message: 'is too short' }],
          },
        },
        400
      )
    );
    element = await createComponent(fetchFn);

    await clickSave(element);

    expect(text(q(element, '[data-field-error="settings.application_id"]'))).toBe(
      'must be numeric'
    );
    expect(text(q(element, '[data-field-error="secrets.bot_token"]'))).toBe('is too short');
    const summary = text(q(element, '[data-section-errors="configuration"]'));
    expect(summary).toContain('must be numeric');
    expect(summary).toContain('is too short');
  });

  it('a path with no settings/secrets group is placed only when its key is in exactly one group', async () => {
    const detail = {
      ...makeDiscordDetail(),
      settings: { application_id: '123', guild_ids: '', shared: 'x' },
      has_secrets: { bot_token: true, shared: true },
    };
    const { fetchFn } = handler(
      jsonResponse(
        {
          error: 'validation_failed',
          errors: [
            { Path: 'bot_token', Message: 'secret only' },
            { Path: 'shared', Message: 'in both groups' },
            { Path: 'unknown_key', Message: 'in no group' },
          ],
        },
        400
      ),
      detail
    );
    element = await createComponent(fetchFn);

    await clickSave(element);

    expect(text(q(element, '[data-field-error="secrets.bot_token"]'))).toBe('secret only');
    expect(q(element, '[data-field-error="settings.shared"]')).toBeNull();
    expect(q(element, '[data-field-error="secrets.shared"]')).toBeNull();
    const summary = text(q(element, '[data-section-errors="configuration"]'));
    expect(summary).toContain('in both groups');
    expect(summary).toContain('in no group');
  });

  it('the save payload is unchanged by the error handling', async () => {
    const { fetchFn, puts } = handler(
      jsonResponse({ error: 'validation_failed', errors: [{ Path: 'x', Message: 'bad' }] }, 400)
    );
    element = await createComponent(fetchFn);

    await clickSave(element);
    await clickSave(element);

    // Nothing was edited, so no setting is sent (ptone/scion#3913).
    const expected = { settings: {} };
    expect(puts).toEqual([expected, expected]);
  });

  it('revision_conflict shows the changed-since-loaded notice; Reload refetches the integration', async () => {
    const { fetchFn, counts } = handler(
      jsonResponse({ error: 'revision_conflict', message: 'changed', conflicted: [] }, 409)
    );
    element = await createComponent(fetchFn);

    await clickSave(element);
    const notice = q(element, '[data-settings-conflict]');
    expect(text(notice)).toContain('Settings changed since you loaded them');

    const before = counts.detailGets;
    (notice!.querySelector('[data-settings-reload]') as HTMLElement).click();
    await new Promise((resolve) => setTimeout(resolve, 200));
    await (element as any).updateComplete;
    expect(counts.detailGets).toBe(before + 1);
    expect(q(element, '[data-settings-conflict]')).toBeNull();
  });

  it('layer0_rejected names the deployment-managed key', async () => {
    const { fetchFn } = handler(
      jsonResponse({ error: 'layer0_rejected', keys: ['plugins.broker.discord.mode'] }, 422)
    );
    element = await createComponent(fetchFn);

    await clickSave(element);

    const notice = text(q(element, '[data-settings-layer0]'));
    expect(notice).toContain('cannot be changed here');
    expect(notice).toContain('plugins.broker.discord.mode');
  });

  it('an unknown error keeps the generic message plus the server text', async () => {
    const { fetchFn } = handler(
      jsonResponse(
        { error: { code: 'forbidden', message: 'these keys require an interactive session' } },
        403
      )
    );
    element = await createComponent(fetchFn);

    await clickSave(element);

    expect(text(q(element, '.status-message.error'))).toBe(
      'Failed to save configuration: these keys require an interactive session'
    );
  });

  it('a malformed error body falls back to the generic message', async () => {
    const { fetchFn } = handler(() => new Response('not json', { status: 500 }));
    element = await createComponent(fetchFn);

    await clickSave(element);

    expect(text(q(element, '.status-message.error'))).toBe('Failed to save configuration');
    expect(q(element, '[data-section-errors]')).toBeNull();
  });
});

// ── Save payload covers every shown field (ptone/scion#3924) ──
//
// Integration settings are per-integration plugin settings saved to
// PUT /api/v1/admin/integrations/<name>/config, not opsettings registry keys,
// so only the "every shown field is sent, explicitly when cleared" half of
// the admin settings payload check applies here. Each platform's
// Configuration fields are cleared through their own controls, plus one
// server-reported key the page has no definition for.

describe('scion-page-admin-integrations — cleared config save (ptone/scion#3924)', () => {
  let element: HTMLElement | null = null;

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  /** Integration name to the platform the page resolves it to (resolvePlatform). */
  const INTEGRATIONS = ['telegram', 'discord', 'slack', 'chat-app', 'a2a-bridge', 'teams'];

  it.each(INTEGRATIONS)(
    '%s: every shown Configuration field is sent when cleared',
    async (name) => {
      let captured: Record<string, unknown> | null = null;
      const detail = {
        name,
        platform: name,
        self_managed: false,
        // A key the page has no field definition for renders as a plain input.
        settings: { extra_server_key: 'value' },
        has_secrets: {},
        status: { connected: true, version: '0.1.0' },
      };
      Object.defineProperty(window, 'location', {
        value: { pathname: `/admin/integrations/${name}` },
        writable: true,
      });
      vi.stubGlobal(
        'fetch',
        vi.fn(
          createFetchHandler(detail, {
            putHandler: (body) => {
              captured = body;
              return { status: 200, body: {} };
            },
          })
        )
      );
      await import('./admin-integrations-chat.js');
      element = document.createElement('scion-admin-integrations-chat');
      document.body.appendChild(element);
      const el = element as any;
      await el.updateComplete;
      await new Promise((resolve) => setTimeout(resolve, 200));
      await el.updateComplete;

      const configSection = queryAll(element, '.section').find(
        (s) => s.querySelector('.section-title')?.textContent?.trim() === 'Configuration'
      );
      expect(configSection).toBeDefined();
      const fields = Array.from(configSection!.querySelectorAll('.form-grid > .form-field'));
      expect(fields.length).toBeGreaterThan(1);

      type Control = HTMLElement & { value?: string; checked?: boolean };
      const controls = fields.map((field) => {
        const control = field.querySelector('sl-input, sl-select, sl-switch, sl-textarea');
        expect(control, field.querySelector('label')?.textContent ?? '').not.toBeNull();
        return control as Control;
      });

      async function setAllAndSave(set: (c: Control, i: number) => void) {
        captured = null;
        for (const [i, control] of controls.entries()) {
          set(control, i);
          control.dispatchEvent(new Event('sl-change'));
          await el.updateComplete;
        }
        const saveBtn = queryAll(element!, 'sl-button[variant="primary"]').find(
          (b) => b.textContent?.trim() === 'Save Configuration'
        );
        (saveBtn as HTMLElement).click();
        await new Promise((resolve) => setTimeout(resolve, 300));
        expect(captured).not.toBeNull();
        return (captured as unknown as { settings: Record<string, string> }).settings;
      }

      // Each shown field reaches the payload: give every control a distinct
      // value and find each one in the sent settings.
      const isSwitch = (c: Control) => c.tagName === 'SL-SWITCH';
      const filled = await setAllAndSave((c, i) => {
        if (isSwitch(c)) c.checked = true;
        else c.value = `value-${i}`;
      });
      const sentValues = Object.values(filled);
      const notSent = controls
        .map((c, i) => (isSwitch(c) ? null : `value-${i}`))
        .filter((v): v is string => v !== null && !sentValues.includes(v));
      expect(notSent, 'shown fields missing from the save payload').toEqual([]);

      // Cleared (the reload after the save shows the stored values again):
      // a stored key is sent as null, which deletes it on the hub; a field
      // with no stored value, cleared or set to its default, is not sent,
      // so plugin defaults are never written (ptone/scion#3913).
      const cleared = await setAllAndSave((c) => {
        if (isSwitch(c)) c.checked = false;
        else c.value = '';
      });
      expect(cleared).toEqual({ extra_server_key: null });
    }
  );
});

describe('scion-page-admin-integrations — Telegram webhook secret requirement (ptone/scion#4541)', () => {
  let element: HTMLElement | null = null;

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  async function renderTelegram(inboundMode: string) {
    const detail = {
      name: 'telegram',
      platform: 'telegram',
      self_managed: false,
      settings: { inbound_mode: inboundMode },
      has_secrets: { bot_token: true },
      status: { connected: true, version: '0.1.0' },
    };
    Object.defineProperty(window, 'location', {
      value: { pathname: '/admin/integrations/telegram' },
      writable: true,
    });
    vi.stubGlobal('fetch', vi.fn(createFetchHandler(detail)));
    await import('./admin-integrations-chat.js');
    element = document.createElement('scion-admin-integrations-chat');
    document.body.appendChild(element);
    const el = element as any;
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 200));
    await el.updateComplete;
    return el as HTMLElement & { updateComplete: Promise<boolean> };
  }

  function webhookSecretRequired(el: HTMLElement): boolean {
    const row = queryAll(el, '.secret-row').find((r) =>
      r.querySelector('.secret-key')?.textContent?.includes('Webhook Secret')
    );
    expect(row, 'Webhook Secret row').toBeDefined();
    return row!.querySelector('.required-tag') !== null;
  }

  it('marks Webhook Secret required when inbound mode is webhook', async () => {
    const el = await renderTelegram('webhook');
    expect(webhookSecretRequired(el)).toBe(true);
  });

  it('does not mark Webhook Secret required in poll mode', async () => {
    const el = await renderTelegram('poll');
    expect(webhookSecretRequired(el)).toBe(false);
  });

  it('follows an edit of the inbound mode field', async () => {
    const el = await renderTelegram('poll');
    const field = queryAll(el, '.form-field').find((f) =>
      f.querySelector('label')?.textContent?.includes('Inbound Mode')
    );
    const input = field?.querySelector('sl-input') as (HTMLElement & { value: string }) | null;
    expect(input).not.toBeNull();
    input!.value = 'webhook';
    input!.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    expect(webhookSecretRequired(el)).toBe(true);
  });
});

describe('scion-page-admin-integrations — plugin defaults are placeholders (ptone/scion#3913)', () => {
  let element: HTMLElement | null = null;

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  async function render(name: string, settings: Record<string, string>) {
    const puts: Array<Record<string, unknown>> = [];
    const detail = {
      name,
      platform: name,
      self_managed: false,
      settings,
      has_secrets: {},
      status: { connected: true, version: '0.1.0' },
    };
    Object.defineProperty(window, 'location', {
      value: { pathname: `/admin/integrations/${name}` },
      writable: true,
    });
    vi.stubGlobal(
      'fetch',
      vi.fn(
        createFetchHandler(detail, {
          putHandler: (body) => {
            puts.push(body);
            return { status: 200, body: {} };
          },
        })
      )
    );
    await import('./admin-integrations-chat.js');
    element = document.createElement('scion-admin-integrations-chat');
    document.body.appendChild(element);
    const el = element as any;
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 200));
    await el.updateComplete;
    return { el: el as HTMLElement & { updateComplete: Promise<boolean> }, puts };
  }

  async function save(el: HTMLElement) {
    const saveBtn = queryAll(el, 'sl-button[variant="primary"]').find(
      (b) => b.textContent?.trim() === 'Save Configuration'
    );
    (saveBtn as HTMLElement).click();
    await new Promise((resolve) => setTimeout(resolve, 300));
  }

  function fieldControl(el: HTMLElement, label: string): HTMLElement & { value: string } {
    const field = queryAll(el, '.form-field').find(
      (f) => f.querySelector('label')?.textContent?.trim() === label
    );
    expect(field, label).toBeDefined();
    return field!.querySelector('sl-input, sl-select, sl-switch') as HTMLElement & {
      value: string;
    };
  }

  it('shows a text default as the placeholder, not the value, and does not save it', async () => {
    const { el, puts } = await render('telegram', {});
    const input = queryAll(el, 'sl-input').find(
      (i) => i.getAttribute('placeholder') === ':9094'
    ) as (HTMLElement & { value: string }) | undefined;
    expect(input, 'webhook listen input with the default as placeholder').toBeDefined();
    expect(input!.value).toBe('');

    await save(el);
    expect(puts).toEqual([{ settings: {} }]);
  });

  it('a select set to its default with no stored value is not saved; another value is', async () => {
    const { el, puts } = await render('a2a-bridge', {});
    const select = fieldControl(el, 'Auth Scheme');
    expect(select.value).toBe('none');

    select.value = 'none';
    select.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    await save(el);
    expect(puts.at(-1)).toEqual({ settings: {} });

    const again = fieldControl(el, 'Auth Scheme');
    again.value = 'bearer';
    again.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    await save(el);
    expect(puts.at(-1)).toEqual({ settings: { auth_scheme: 'bearer' } });
  });

  it('Use default on a stored switch sends null, deleting the stored key', async () => {
    const { el, puts } = await render('a2a-bridge', { rate_limit_enabled: 'true' });
    expect(queryAll(el, '[data-use-default="auth_scheme"]')).toHaveLength(0);
    const useDefault = queryAll(el, '[data-use-default="rate_limit_enabled"]');
    expect(useDefault).toHaveLength(1);
    (useDefault[0] as HTMLElement).click();
    await el.updateComplete;
    expect(queryAll(el, '[data-use-default="rate_limit_enabled"]')).toHaveLength(0);

    await save(el);
    expect(puts).toEqual([{ settings: { rate_limit_enabled: null } }]);
  });
});

describe('integrationSettingsPayload (ptone/scion#3913)', () => {
  const fields = [
    { key: 'mode', defaultValue: 'poll' },
    { key: 'listen', defaultValue: ':9094' },
    { key: 'name', defaultValue: '' },
  ];

  it('sends nothing when nothing changed', () => {
    expect(integrationSettingsPayload({ mode: 'webhook' }, { mode: 'webhook' }, fields)).toEqual(
      {}
    );
    expect(integrationSettingsPayload({}, {}, fields)).toEqual({});
  });

  it('does not send an unset key left empty or set to its default', () => {
    expect(integrationSettingsPayload({ name: '', mode: 'poll' }, {}, fields)).toEqual({});
  });

  it('sends a changed or newly set value', () => {
    expect(
      integrationSettingsPayload({ mode: 'webhook', listen: ':9095' }, { mode: 'poll' }, fields)
    ).toEqual({ mode: 'webhook', listen: ':9095' });
  });

  it('sends a stored value equal to the default when the user keeps it explicitly', () => {
    expect(integrationSettingsPayload({ mode: 'poll' }, { mode: 'webhook' }, fields)).toEqual({
      mode: 'poll',
    });
  });

  it('sends null for a cleared or reset stored key, and keeps a stored empty value', () => {
    expect(
      integrationSettingsPayload(
        { listen: '', name: '' },
        { listen: ':1', name: '', mode: 'x' },
        fields
      )
    ).toEqual({ listen: null, mode: null });
  });

  it('treats server keys with no field definition the same way', () => {
    expect(integrationSettingsPayload({ extra: '' }, { extra: 'v' }, fields)).toEqual({
      extra: null,
    });
    expect(integrationSettingsPayload({ extra: 'w' }, {}, fields)).toEqual({ extra: 'w' });
  });
});

describe('scion-page-admin-integrations — plugin Update relocation notice and warnings (ptone/scion#8126)', () => {
  let element: HTMLElement | null = null;

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  async function renderWithUpdateQueue(
    updateResponses: Array<Record<string, unknown> | (() => Response)>
  ): Promise<ScionAdminIntegrationsChat> {
    const base = createFetchHandler(makeDiscordDetail());
    let callIdx = 0;

    const handler = (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'POST' && path.endsWith('/api/v1/admin/integrations/discord/update')) {
        const entry = updateResponses[Math.min(callIdx, updateResponses.length - 1)] ?? {
          status: 'ok',
        };
        callIdx++;
        if (typeof entry === 'function') {
          return Promise.resolve(entry());
        }
        return Promise.resolve(
          new Response(JSON.stringify(entry), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return base(url, init);
    };

    await import('./admin-integrations-chat.js');
    const el = await createComponent(handler);
    element = el;
    return el;
  }

  async function clickUpdate(el: ScionAdminIntegrationsChat): Promise<void> {
    const updateBtn = queryAll(el, 'sl-button').find((b) => b.textContent?.trim() === 'Update') as
      | HTMLElement
      | undefined;
    expect(updateBtn, 'Update button').toBeDefined();
    updateBtn!.click();
    await new Promise((resolve) => setTimeout(resolve, 250));
    await el.updateComplete;
  }

  it('shows a non-alarming relocation notice without a duplicate yellow warning alert for the server relocation warning', async () => {
    const oldPath = '/usr/local/bin/scion-plugin-discord';
    const newPath = '/var/lib/scion/.scion/plugins/broker/scion-plugin-discord';
    const relocationWarn = `plugin "discord" binary in /usr/local/bin could not be overwritten; installed updated binary to ${newPath} (stale copy at ${oldPath} was left untouched)`;
    const el = await renderWithUpdateQueue([
      {
        status: 'ok',
        relocated_from: oldPath,
        binary_path: newPath,
        warnings: [relocationWarn],
      },
    ]);

    await clickUpdate(el);

    expect(shadowText(el)).toContain('Integration updated successfully');
    const relocationAlerts = queryAll(el, 'sl-alert.update-relocation-notice');
    expect(relocationAlerts).toHaveLength(1);
    expect(relocationAlerts[0].getAttribute('variant')).toBe('primary');
    const noticeText = relocationAlerts[0].textContent ?? '';
    expect(noticeText).toContain(oldPath);
    expect(noticeText).toContain(newPath);
    expect(queryAll(el, 'sl-alert.update-warnings-notice')).toHaveLength(0);
  });

  it('surfaces warnings when Update returns warnings without relocation', async () => {
    const warningMsg =
      'plugin "discord" updated, but its message routing was not fully restored: broker offline';
    const el = await renderWithUpdateQueue([
      {
        status: 'ok',
        warnings: [warningMsg],
      },
    ]);

    await clickUpdate(el);

    expect(shadowText(el)).toContain('Integration updated successfully');
    expect(queryAll(el, 'sl-alert.update-relocation-notice')).toHaveLength(0);
    const warningAlerts = queryAll(el, 'sl-alert.update-warnings-notice');
    expect(warningAlerts).toHaveLength(1);
    expect(warningAlerts[0].getAttribute('variant')).toBe('warning');
    expect(warningAlerts[0].textContent ?? '').toContain(warningMsg);
  });

  it('suppresses only the server relocation warning while showing other warnings alongside the relocation notice', async () => {
    const oldPath = '/usr/local/bin/scion-plugin-discord';
    const newPath = '/var/lib/scion/.scion/plugins/broker/scion-plugin-discord';
    const relocationWarn = `plugin "discord" binary in /usr/local/bin could not be overwritten; installed updated binary to ${newPath} (stale copy at ${oldPath} was left untouched)`;
    const routingWarn =
      'plugin "discord" updated, but its message routing was not fully restored: timeout';
    const wiringWarn = 'plugin "discord" is not wired into the FanOut event bus';
    const el = await renderWithUpdateQueue([
      {
        status: 'ok',
        relocated_from: oldPath,
        binary_path: newPath,
        warnings: [relocationWarn, routingWarn, wiringWarn],
      },
    ]);

    await clickUpdate(el);

    const relocationAlerts = queryAll(el, 'sl-alert.update-relocation-notice');
    expect(relocationAlerts).toHaveLength(1);
    expect(relocationAlerts[0].textContent ?? '').toContain(oldPath);
    expect(relocationAlerts[0].textContent ?? '').toContain(newPath);

    const warningAlerts = queryAll(el, 'sl-alert.update-warnings-notice');
    expect(warningAlerts).toHaveLength(1);
    const warningsText = warningAlerts[0].textContent ?? '';
    expect(warningsText).not.toContain('could not be overwritten; installed updated binary to');
    expect(warningsText).toContain(routingWarn);
    expect(warningsText).toContain(wiringWarn);
  });

  it('shows no relocation notice or warning alert when neither relocated_from nor warnings is returned', async () => {
    const el = await renderWithUpdateQueue([
      {
        status: 'ok',
        binary_path: '/var/lib/scion/.scion/plugins/broker/scion-plugin-discord',
      },
    ]);

    await clickUpdate(el);

    expect(shadowText(el)).toContain('Integration updated successfully');
    expect(queryAll(el, 'sl-alert.update-relocation-notice')).toHaveLength(0);
    expect(queryAll(el, 'sl-alert.update-warnings-notice')).toHaveLength(0);
  });

  it('treats an empty or non-JSON 200 Update response body as plain success with no extra notices or errors', async () => {
    const el = await renderWithUpdateQueue([(): Response => new Response('', { status: 200 })]);

    await clickUpdate(el);

    expect(shadowText(el)).toContain('Integration updated successfully');
    expect(queryAll(el, '.status-message.error')).toHaveLength(0);
    expect(queryAll(el, 'sl-alert.update-relocation-notice')).toHaveLength(0);
    expect(queryAll(el, 'sl-alert.update-warnings-notice')).toHaveLength(0);
  });

  it('clears prior relocation notice and warnings on a subsequent in-place Update', async () => {
    const oldPath = '/usr/local/bin/scion-plugin-discord';
    const newPath = '/var/lib/scion/.scion/plugins/broker/scion-plugin-discord';
    const el = await renderWithUpdateQueue([
      {
        status: 'ok',
        relocated_from: oldPath,
        binary_path: newPath,
        warnings: [
          'plugin "discord" updated, but its message routing was not fully restored: timeout',
        ],
      },
      {
        status: 'ok',
        binary_path: newPath,
      },
    ]);

    await clickUpdate(el);
    expect(queryAll(el, 'sl-alert.update-relocation-notice')).toHaveLength(1);
    expect(queryAll(el, 'sl-alert.update-warnings-notice')).toHaveLength(1);

    await clickUpdate(el);
    expect(queryAll(el, 'sl-alert.update-relocation-notice')).toHaveLength(0);
    expect(queryAll(el, 'sl-alert.update-warnings-notice')).toHaveLength(0);
  });
});

describe('scion-page-admin-integrations — tab shell and routing (M2.1)', () => {
  let element: HTMLElement | null = null;
  const originalLocation = window.location;

  beforeAll(async () => {
    await import('./admin-integrations.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    Object.defineProperty(window, 'location', {
      value: originalLocation,
      writable: true,
      configurable: true,
    });
    vi.restoreAllMocks();
  });

  function stubLocation(pathname: string) {
    Object.defineProperty(window, 'location', {
      value: { pathname, search: '' },
      writable: true,
      configurable: true,
    });
    vi.spyOn(window.history, 'replaceState').mockImplementation((_s, _t, url) => {
      if (typeof url === 'string') {
        (window.location as { pathname: string }).pathname = url;
      }
    });
    vi.spyOn(window.history, 'pushState').mockImplementation((_s, _t, url) => {
      if (typeof url === 'string') {
        (window.location as { pathname: string }).pathname = url;
      }
    });
  }

  it('shows Chat and GitHub tabs on /admin/integrations when GET /api/v1/github-app succeeds', async () => {
    stubLocation('/admin/integrations');
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/github-app')) {
          return Promise.resolve(
            new Response(JSON.stringify({ configured: true, app_id: 42 }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
      ]);
      expect(element!.shadowRoot?.querySelector('scion-admin-integrations-chat')).not.toBeNull();
    });
  });

  it('hides the GitHub tab when GET /api/v1/github-app returns 403', async () => {
    stubLocation('/admin/integrations');
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/github-app')) {
          return Promise.resolve(new Response('forbidden', { status: 403 }));
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual(['chat']);
    });
  });

  it('redirects legacy /admin/integrations/{name} to /admin/integrations/chat/{name} and renders Chat detail', async () => {
    stubLocation('/admin/integrations/discord');
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/github-app')) {
          return Promise.resolve(
            new Response(JSON.stringify({ configured: false }), { status: 200 })
          );
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(window.location.pathname).toBe('/admin/integrations/chat/discord');
      const chatEl = element!.shadowRoot?.querySelector(
        'scion-admin-integrations-chat'
      ) as HTMLElement | null;
      expect(chatEl).not.toBeNull();
      expect((chatEl as unknown as { integrationName: string | null }).integrationName).toBe(
        'discord'
      );
    });
  });

  it('legacyIntegrationRedirect redirects unknown segments and leaves tab ids untouched', async () => {
    const { legacyIntegrationRedirect, parseIntegrationsRoute } =
      await import('./admin-integrations-tabs.js');
    expect(legacyIntegrationRedirect('/admin/integrations/telegram')).toBe(
      '/admin/integrations/chat/telegram'
    );
    expect(legacyIntegrationRedirect('/admin/integrations/chat')).toBeNull();
    expect(legacyIntegrationRedirect('/admin/integrations/github')).toBeNull();
    expect(legacyIntegrationRedirect('/admin/integrations')).toBeNull();
    // Malformed percent-encoding does not throw and does not match.
    expect(legacyIntegrationRedirect('/admin/integrations/%E0')).toBeNull();
    expect(parseIntegrationsRoute('/admin/integrations/%E0')).toEqual({
      tabId: null,
      subPath: null,
    });
    // Sub-paths under github do not enter detail view.
    expect(parseIntegrationsRoute('/admin/integrations/github/extra')).toEqual({
      tabId: 'github',
      subPath: null,
    });
  });

  it('403 on /admin/integrations/github falls back to /admin/integrations/chat using replaceState without adding history', async () => {
    stubLocation('/admin/integrations/github');
    const historyLengthBefore = window.history.length;
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/github-app')) {
          return Promise.resolve(new Response('forbidden', { status: 403 }));
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(window.location.pathname).toBe('/admin/integrations/chat');
    });
    expect(window.history.length).toBe(historyLengthBefore);
    expect(window.history.pushState).not.toHaveBeenCalled();
    expect(window.history.replaceState).toHaveBeenCalled();
  });

  it('keeps the GitHub tab visible on transient 500 so the card can show its own load error', async () => {
    stubLocation('/admin/integrations');
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/github-app')) {
          return Promise.resolve(new Response('boom', { status: 500 }));
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
      ]);
    });
  });

  it('R1: github-only caller (hub.github_app.read, no hub.integrations.read) sees only the GitHub tab', async () => {
    stubLocation('/admin/integrations');
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/auth/admin-status')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                isAdmin: true,
                isSuperAdmin: false,
                permissions: ['hub.github_app.read'],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (path.endsWith('/api/v1/github-app')) {
          return Promise.resolve(
            new Response(JSON.stringify({ configured: true, app_id: 42 }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    (element as unknown as { pageData: unknown }).pageData = {
      path: '/admin/integrations',
      title: 'Integrations',
      user: { id: 'u-gh-only', email: 'gh@example.com', name: 'GH Admin', role: 'admin' },
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual(['github']);
      expect(element!.shadowRoot?.querySelector('scion-admin-integrations-github')).not.toBeNull();
    });
  });

  it('R1: integrations-only caller (hub.integrations.read, 403 on github-app) sees only the Chat tab', async () => {
    stubLocation('/admin/integrations');
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/auth/admin-status')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                isAdmin: true,
                isSuperAdmin: false,
                permissions: ['hub.integrations.read'],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (path.endsWith('/api/v1/github-app')) {
          return Promise.resolve(new Response('forbidden', { status: 403 }));
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    (element as unknown as { pageData: unknown }).pageData = {
      path: '/admin/integrations',
      title: 'Integrations',
      user: { id: 'u-chat-only', email: 'chat@example.com', name: 'Chat Admin', role: 'admin' },
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual(['chat']);
      expect(element!.shadowRoot?.querySelector('scion-admin-integrations-chat')).not.toBeNull();
    });
  });

  it('renders Chat immediately without waiting on a slow GET /api/v1/github-app probe', async () => {
    stubLocation('/admin/integrations/chat');
    const base = createFetchHandler(makeDiscordDetail());
    let releaseProbe!: (res: Response) => void;
    const pendingProbe = new Promise<Response>((resolve) => {
      releaseProbe = resolve;
    });
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/github-app')) {
          return pendingProbe;
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    // Chat mounts while the GitHub probe is still unresolved.
    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual(['chat']);
      expect(element!.shadowRoot?.querySelector('scion-admin-integrations-chat')).not.toBeNull();
    });

    // Once the probe resolves 200, the GitHub tab appears alongside Chat.
    releaseProbe(
      new Response(JSON.stringify({ configured: true, app_id: 42 }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
      ]);
    });
  });

  it('registers Skill Registries last in INTEGRATION_TABS and updates the page description', async () => {
    const { INTEGRATION_TABS } = await import('./admin-integrations-tabs.js');
    expect(INTEGRATION_TABS.map((t) => t.id)).toEqual([
      'chat',
      'github',
      'jira',
      'scim',
      'scm-providers',
      'skill-registries',
    ]);

    stubLocation('/admin/integrations');
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/github-app')) {
          return Promise.resolve(new Response('forbidden', { status: 403 }));
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(shadowText(element!)).toContain(
        'Connect this hub to chat platforms, code hosts and skill registries.'
      );
    });
  });

  it('legacyIntegrationRedirect and parseIntegrationsRoute handle /admin/skill-registries[/:id]', async () => {
    const { legacyIntegrationRedirect, parseIntegrationsRoute } =
      await import('./admin-integrations-tabs.js');
    expect(legacyIntegrationRedirect('/admin/skill-registries')).toBe(
      '/admin/integrations/skill-registries'
    );
    expect(legacyIntegrationRedirect('/admin/skill-registries/reg-42')).toBe(
      '/admin/integrations/skill-registries/reg-42'
    );
    expect(legacyIntegrationRedirect('/admin/skill-registries/%E0')).toBeNull();
    expect(legacyIntegrationRedirect('/admin/integrations/skill-registries')).toBeNull();
    expect(parseIntegrationsRoute('/admin/integrations/skill-registries')).toEqual({
      tabId: 'skill-registries',
      subPath: null,
    });
    expect(parseIntegrationsRoute('/admin/integrations/skill-registries/reg-42')).toEqual({
      tabId: 'skill-registries',
      subPath: 'reg-42',
    });
  });

  it('skill.register-only caller sees only Skill Registries tab, lists registries, creates, and opens detail', async () => {
    stubLocation('/admin/integrations');
    const registries: Array<Record<string, unknown>> = [
      {
        id: 'reg-1',
        name: 'anthropic-skills',
        endpoint: 'https://skills.example.com',
        type: 'hub',
        trustLevel: 'pinned',
        status: 'active',
        created: '2026-12-01T00:00:00Z',
        updated: '2026-12-01T00:00:00Z',
      },
    ];
    let createdPayload: Record<string, unknown> | null = null;
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/auth/admin-status')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                isAdmin: false,
                isSuperAdmin: false,
                permissions: ['skill.register'],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (path.endsWith('/api/v1/github-app')) {
          return Promise.resolve(new Response('forbidden', { status: 403 }));
        }
        if (path.endsWith('/api/v1/skill-registries') && init?.method === 'POST') {
          createdPayload = JSON.parse(init.body as string);
          registries.push({
            id: 'reg-2',
            ...createdPayload,
            status: 'active',
            created: '2026-12-02T00:00:00Z',
            updated: '2026-12-02T00:00:00Z',
          });
          return Promise.resolve(
            new Response(JSON.stringify(registries[1]), {
              status: 201,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (path.endsWith('/api/v1/skill-registries')) {
          return Promise.resolve(
            new Response(JSON.stringify({ registries }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    (element as unknown as { pageData: unknown }).pageData = {
      path: '/admin/integrations',
      title: 'Integrations',
      user: {
        id: 'u-skill-only',
        email: 'skills@example.com',
        name: 'Skill Admin',
        role: 'member',
      },
    };
    document.body.appendChild(element);

    let listEl: HTMLElement | null = null;
    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'skill-registries',
      ]);
      listEl = element!.shadowRoot?.querySelector(
        'scion-page-admin-skill-registries'
      ) as HTMLElement | null;
      expect(listEl).not.toBeNull();
      expect(listEl!.shadowRoot?.querySelector('h1')).toBeNull();
      expect(shadowText(listEl!)).toContain('anthropic-skills');
      expect(shadowText(listEl!)).toContain('Create Registry');
      const skillsLink = listEl!.shadowRoot?.querySelector(
        '.embedded-description a[href="/skills"]'
      ) as HTMLAnchorElement | null;
      expect(skillsLink).not.toBeNull();
      expect(skillsLink!.textContent?.trim()).toBe('Skills');
    });

    // Clicking a row dispatches nav-click to /admin/integrations/skill-registries/:id.
    let navigatedPath: string | null = null;
    const navListener = (e: Event) => {
      navigatedPath = (e as CustomEvent<{ path: string }>).detail?.path ?? null;
    };
    document.addEventListener('nav-click', navListener);
    try {
      const row = listEl!.shadowRoot?.querySelector('tbody tr.clickable') as HTMLElement | null;
      expect(row).not.toBeNull();
      row!.click();
      expect(navigatedPath).toBe('/admin/integrations/skill-registries/reg-1');
    } finally {
      document.removeEventListener('nav-click', navListener);
    }

    // Create Registry works from the embedded tab.
    const createBtn = Array.from(listEl!.shadowRoot?.querySelectorAll('sl-button') ?? []).find(
      (b) => b.textContent?.trim().includes('Create Registry')
    ) as HTMLElement | undefined;
    expect(createBtn).toBeDefined();
    createBtn!.click();
    await (listEl as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    const inputs = Array.from(
      listEl!.shadowRoot?.querySelectorAll('sl-dialog sl-input') ?? []
    ) as (HTMLElement & { value: string })[];
    inputs[0].value = 'team-internal';
    inputs[0].dispatchEvent(new Event('sl-input'));
    inputs[1].value = 'https://internal.example.com';
    inputs[1].dispatchEvent(new Event('sl-input'));
    await (listEl as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    const submitBtn = Array.from(
      listEl!.shadowRoot?.querySelectorAll('sl-dialog sl-button[variant="primary"]') ?? []
    ).find((b) => b.textContent?.trim() === 'Create') as HTMLElement | undefined;
    expect(submitBtn).toBeDefined();
    submitBtn!.click();

    await vi.waitFor(() => {
      expect(createdPayload).toMatchObject({
        name: 'team-internal',
        endpoint: 'https://internal.example.com',
      });
      expect(shadowText(listEl!)).toContain('team-internal');
    });
  });

  it('redirects legacy /admin/skill-registries/:id via replaceState and renders Skill Registry detail', async () => {
    stubLocation('/admin/skill-registries/reg-42');
    const historyLengthBefore = window.history.length;
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/auth/admin-status')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                isAdmin: false,
                isSuperAdmin: false,
                permissions: ['skill.register'],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (path.endsWith('/api/v1/skill-registries/reg-42')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'reg-42',
                name: 'anthropic-skills',
                endpoint: 'https://skills.example.com',
                type: 'hub',
                trustLevel: 'trusted',
                status: 'active',
                created: '2026-12-01T00:00:00Z',
                updated: '2026-12-01T00:00:00Z',
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    (element as unknown as { pageData: unknown }).pageData = {
      path: '/admin/integrations/skill-registries/reg-42',
      title: 'Skill Registry',
      user: {
        id: 'u-skill-detail',
        email: 'skills@example.com',
        name: 'Skill Admin',
        role: 'member',
      },
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(window.location.pathname).toBe('/admin/integrations/skill-registries/reg-42');
      const detailEl = element!.shadowRoot?.querySelector(
        'scion-page-admin-skill-registry-detail'
      ) as HTMLElement | null;
      expect(detailEl).not.toBeNull();
      expect((detailEl as unknown as { registryId: string }).registryId).toBe('reg-42');
      expect(shadowText(detailEl!)).toContain('https://skills.example.com');
    });

    expect(window.history.length).toBe(historyLengthBefore);
    expect(window.history.pushState).not.toHaveBeenCalled();
    expect(window.history.replaceState).toHaveBeenCalledWith(
      expect.any(Object),
      '',
      '/admin/integrations/skill-registries/reg-42'
    );
  });

  it('percent-encodes decoded registryId in skill-registry detail API requests', async () => {
    stubLocation('/admin/integrations/skill-registries/a%2Fb');
    const fetchedPaths: string[] = [];
    const base = createFetchHandler(makeDiscordDetail());
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        fetchedPaths.push(path);
        if (path.endsWith('/api/v1/auth/admin-status')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                isAdmin: false,
                isSuperAdmin: false,
                permissions: ['skill.register'],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (path.endsWith('/api/v1/skill-registries/a%2Fb')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'a/b',
                name: 'encoded-registry',
                endpoint: 'https://skills.example.com',
                type: 'hub',
                trustLevel: 'trusted',
                status: 'active',
                created: '2026-12-01T00:00:00Z',
                updated: '2026-12-01T00:00:00Z',
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-integrations');
    (element as unknown as { pageData: unknown }).pageData = {
      path: '/admin/integrations/skill-registries/a%2Fb',
      title: 'Skill Registry',
      user: {
        id: 'u-skill-encoded',
        email: 'skills@example.com',
        name: 'Skill Admin',
        role: 'member',
      },
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      const detailEl = element!.shadowRoot?.querySelector(
        'scion-page-admin-skill-registry-detail'
      ) as HTMLElement | null;
      expect(detailEl).not.toBeNull();
      expect(shadowText(detailEl!)).toContain('encoded-registry');
    });

    expect(fetchedPaths).toContain('/api/v1/skill-registries/a%2Fb');
    expect(fetchedPaths).not.toContain('/api/v1/skill-registries/a/b');
  });
});

describe('Teams and Slack db_path plugin defaults (ptone/scion#5561)', () => {
  let element: ScionAdminIntegrationsChat | null = null;

  beforeAll(async () => {
    await import('./admin-integrations-chat.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  async function renderIntegrationDetail(
    name: string,
    settings: Record<string, string>
  ): Promise<ScionAdminIntegrationsChat> {
    Object.defineProperty(window, 'location', {
      value: { pathname: `/admin/integrations/${name}` },
      writable: true,
    });
    const detail = {
      name,
      platform: name,
      self_managed: false,
      settings,
      has_secrets: {},
      status: { connected: true, version: '0.1.0' },
    };
    vi.stubGlobal('fetch', vi.fn(createFetchHandler(detail)));
    const el = document.createElement(
      'scion-admin-integrations-chat'
    ) as ScionAdminIntegrationsChat;
    el.integrationName = name;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('sl-input').length).toBeGreaterThan(0);
    });
    element = el;
    return el;
  }

  function findInputByLabel(el: ScionAdminIntegrationsChat, labelText: string): HTMLInputElement {
    const fields = Array.from(el.shadowRoot?.querySelectorAll('.form-field') ?? []);
    const field = fields.find((f) => f.querySelector('label')?.textContent?.trim() === labelText);
    expect(field).toBeDefined();
    const input = field!.querySelector('sl-input') as HTMLInputElement | null;
    expect(input).not.toBeNull();
    return input!;
  }

  it('shows teams.db as placeholder for Teams when db_path is unset', async () => {
    const el = await renderIntegrationDetail('teams', {});
    const input = findInputByLabel(el, 'Database Path');
    expect(input.value).toBe('');
    expect(input.getAttribute('placeholder')).toBe('teams.db');
  });

  it('preserves an existing stored Teams db_path value in the form', async () => {
    const el = await renderIntegrationDetail('teams', { db_path: '~/.scion/scion-teams.db' });
    const input = findInputByLabel(el, 'Database Path');
    expect(input.value).toBe('~/.scion/scion-teams.db');
    expect(input.getAttribute('placeholder')).toBe('teams.db');
  });

  it('shows slack.db as placeholder for Slack when db_path is unset', async () => {
    const el = await renderIntegrationDetail('slack', {});
    const input = findInputByLabel(el, 'Database Path');
    expect(input.value).toBe('');
    expect(input.getAttribute('placeholder')).toBe('slack.db');
  });
});

describe('Admin integrations — runtime disable and enable', () => {
  let element: ScionAdminIntegrationsChat | null = null;

  beforeAll(async () => {
    await import('./admin-integrations-chat.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  it('disables a running integration and switches actions to Enable with Disabled badge', async () => {
    let disabled = false;
    const calls: string[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const path = new URL(url, 'http://localhost').pathname;
        const method = init?.method ?? 'GET';
        calls.push(`${method} ${path}`);

        if (method === 'POST' && path === '/api/v1/admin/integrations/telegram/disable') {
          disabled = true;
          return Promise.resolve(
            new Response(JSON.stringify({ status: 'ok', disabled: true }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (method === 'POST' && path === '/api/v1/admin/integrations/telegram/enable') {
          disabled = false;
          return Promise.resolve(
            new Response(JSON.stringify({ status: 'ok', disabled: false }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (path === '/api/v1/admin/integrations/telegram') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                name: 'telegram',
                platform: 'telegram',
                self_managed: false,
                deployment_mode: 'plugin',
                disabled,
                settings: { inbound_mode: 'polling' },
                has_secrets: { bot_token: true },
                status: disabled
                  ? { connected: false, health: 'disabled', message: 'Integration is disabled' }
                  : { connected: true, health: 'healthy', version: '0.1.0' },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify([]), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-admin-integrations-chat'
    ) as ScionAdminIntegrationsChat;
    el.integrationName = 'telegram';
    document.body.appendChild(el);
    element = el;

    const findButton = (label: string): HTMLElement | undefined =>
      Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find(
        (b) => b.textContent?.trim() === label
      ) as HTMLElement | undefined;

    await vi.waitFor(() => {
      expect(findButton('Disable')).toBeDefined();
    });
    expect(findButton('Restart')).toBeDefined();
    expect(findButton('Enable')).toBeUndefined();

    // Click Disable.
    findButton('Disable')!.click();
    await vi.waitFor(() => {
      expect(findButton('Enable')).toBeDefined();
    });
    expect(calls).toContain('POST /api/v1/admin/integrations/telegram/disable');
    expect(findButton('Restart')).toBeUndefined();
    expect(findButton('Disable')).toBeUndefined();
    expect(findButton('Save Configuration')).toBeDefined();
    expect(el.shadowRoot?.textContent ?? '').toContain('Disabled');
    expect(el.shadowRoot?.textContent ?? '').toContain('Integration disabled');

    // Click Enable.
    findButton('Enable')!.click();
    await vi.waitFor(() => {
      expect(findButton('Disable')).toBeDefined();
    });
    expect(calls).toContain('POST /api/v1/admin/integrations/telegram/enable');
    expect(findButton('Restart')).toBeDefined();
    expect(el.shadowRoot?.textContent ?? '').toContain('Connected');
    expect(el.shadowRoot?.textContent ?? '').toContain('Integration enabled');
  });
});

describe('scion-admin-integrations-chat — installable integrations heading', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    await import('./admin-integrations-chat.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  it('titles the installable integrations section "Messaging Integrations"', async () => {
    Object.defineProperty(window, 'location', {
      value: { pathname: '/admin/integrations/chat' },
      writable: true,
    });

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path === '/api/v1/admin/integrations/available') {
          return Promise.resolve(
            new Response(
              JSON.stringify([
                { name: 'slack', platform: 'slack' },
                { name: 'a2a-bridge', platform: 'a2a' },
              ]),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (path === '/api/v1/admin/integrations') {
          return Promise.resolve(
            new Response(JSON.stringify([]), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement(
      'scion-admin-integrations-chat'
    ) as ScionAdminIntegrationsChat;
    document.body.appendChild(el);
    element = el;

    await vi.waitFor(() => {
      const headings = Array.from(el.shadowRoot?.querySelectorAll('h1') ?? []).map((h) =>
        h.textContent?.trim()
      );
      expect(headings).toContain('Messaging Integrations');
    });

    const headings = Array.from(el.shadowRoot?.querySelectorAll('h1') ?? []).map((h) =>
      h.textContent?.trim()
    );
    expect(headings).not.toContain('Available Integrations');
  });
});

describe('Admin integrations — remove and unregister dialog', () => {
  let element: ScionAdminIntegrationsChat | null = null;

  beforeAll(async () => {
    await import('./admin-integrations-chat.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  it('opens confirmation dialog for managed integration and navigates to list on DELETE success', async () => {
    const calls: string[] = [];
    const navEvents: string[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const parsed = new URL(url, 'http://localhost');
        const method = init?.method ?? 'GET';
        calls.push(`${method} ${parsed.pathname}${parsed.search}`);

        if (method === 'DELETE' && parsed.pathname === '/api/v1/admin/integrations/telegram') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                status: 'ok',
                name: 'telegram',
                self_managed: false,
                forced: false,
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              name: 'telegram',
              platform: 'telegram',
              self_managed: false,
              deployment_mode: 'plugin',
              disabled: false,
              settings: {},
              has_secrets: { bot_token: true },
              status: { connected: true, health: 'healthy', version: '0.1.0' },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement(
      'scion-admin-integrations-chat'
    ) as ScionAdminIntegrationsChat;
    el.integrationName = 'telegram';
    el.addEventListener('nav-click', (e: Event) => {
      navEvents.push((e as CustomEvent<{ path: string }>).detail.path);
    });
    document.body.appendChild(el);
    element = el;

    const removeBtn = () =>
      el.shadowRoot?.querySelector('sl-button[data-action="remove-integration"]') as
        | HTMLElement
        | undefined;
    const dialog = () =>
      el.shadowRoot?.querySelector('sl-dialog[data-dialog="remove-integration"]') as
        | HTMLElement
        | undefined;
    const confirmBtn = () =>
      el.shadowRoot?.querySelector('sl-button[data-action="confirm-remove-integration"]') as
        | HTMLElement
        | undefined;

    await vi.waitFor(() => {
      expect(removeBtn()).toBeTruthy();
    });
    expect(removeBtn()!.textContent?.trim()).toBe('Remove');
    expect(dialog()!.hasAttribute('open')).toBe(false);

    removeBtn()!.click();
    await vi.waitFor(() => {
      expect(dialog()!.hasAttribute('open')).toBe(true);
    });
    const dialogText = dialog()!.textContent ?? '';
    expect(dialogText).toContain('What will be deleted');
    expect(dialogText).toContain('What will be preserved');
    expect(dialogText).toContain('scion-plugin-telegram');

    confirmBtn()!.click();
    await vi.waitFor(() => {
      expect(calls).toContain('DELETE /api/v1/admin/integrations/telegram');
      expect(navEvents).toEqual(['/admin/integrations/chat']);
    });
  });

  it('labels action Unregister for self-managed integrations and notes external process is untouched', async () => {
    const calls: string[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const parsed = new URL(url, 'http://localhost');
        const method = init?.method ?? 'GET';
        calls.push(`${method} ${parsed.pathname}${parsed.search}`);

        if (method === 'DELETE' && parsed.pathname === '/api/v1/admin/integrations/chat-app') {
          return Promise.resolve(
            new Response(
              JSON.stringify({ status: 'ok', name: 'chat-app', self_managed: true, forced: false }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              name: 'chat-app',
              platform: 'gchat',
              self_managed: true,
              deployment_mode: 'external',
              disabled: false,
              settings: {},
              has_secrets: {},
              status: { connected: true, health: 'healthy' },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement(
      'scion-admin-integrations-chat'
    ) as ScionAdminIntegrationsChat;
    el.integrationName = 'chat-app';
    document.body.appendChild(el);
    element = el;

    const removeBtn = () =>
      el.shadowRoot?.querySelector('sl-button[data-action="remove-integration"]') as
        | HTMLElement
        | undefined;
    const dialog = () =>
      el.shadowRoot?.querySelector('sl-dialog[data-dialog="remove-integration"]') as
        | HTMLElement
        | undefined;
    const confirmBtn = () =>
      el.shadowRoot?.querySelector('sl-button[data-action="confirm-remove-integration"]') as
        | HTMLElement
        | undefined;

    await vi.waitFor(() => {
      expect(removeBtn()).toBeTruthy();
    });
    expect(removeBtn()!.textContent?.trim()).toBe('Unregister');

    removeBtn()!.click();
    await vi.waitFor(() => {
      expect(dialog()!.hasAttribute('open')).toBe(true);
    });
    const dialogText = dialog()!.textContent ?? '';
    expect(dialogText).toContain('external service process');
    expect(dialogText).toContain('scion-chat-app.yaml');
    expect(dialogText).toContain('scion-chat-app-admin.yaml');

    confirmBtn()!.click();
    await vi.waitFor(() => {
      expect(calls).toContain('DELETE /api/v1/admin/integrations/chat-app');
    });
  });

  it('shows bound state on 409 Conflict and retries with force=true on Force Remove', async () => {
    const calls: string[] = [];
    const navEvents: string[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const parsed = new URL(url, 'http://localhost');
        const method = init?.method ?? 'GET';
        calls.push(`${method} ${parsed.pathname}${parsed.search}`);

        if (method === 'DELETE' && parsed.pathname === '/api/v1/admin/integrations/telegram') {
          if (parsed.searchParams.get('force') !== 'true') {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  error: {
                    code: 'conflict',
                    message:
                      'Integration "telegram" has active bound chat state (3 active conversation(s), 2 chat trigger source(s)); pass ?force=true to remove',
                    details: {
                      integration: 'telegram',
                      surface: 'telegram',
                      active_conversations: 3,
                      trigger_sources: 2,
                      force_required: true,
                    },
                  },
                }),
                { status: 409, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({ status: 'ok', name: 'telegram', self_managed: false, forced: true }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              name: 'telegram',
              platform: 'telegram',
              self_managed: false,
              deployment_mode: 'plugin',
              disabled: false,
              settings: {},
              has_secrets: {},
              status: { connected: true, health: 'healthy' },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement(
      'scion-admin-integrations-chat'
    ) as ScionAdminIntegrationsChat;
    el.integrationName = 'telegram';
    el.addEventListener('nav-click', (e: Event) => {
      navEvents.push((e as CustomEvent<{ path: string }>).detail.path);
    });
    document.body.appendChild(el);
    element = el;

    const removeBtn = () =>
      el.shadowRoot?.querySelector('sl-button[data-action="remove-integration"]') as
        | HTMLElement
        | undefined;
    const dialog = () =>
      el.shadowRoot?.querySelector('sl-dialog[data-dialog="remove-integration"]') as
        | HTMLElement
        | undefined;
    const confirmBtn = () =>
      el.shadowRoot?.querySelector('sl-button[data-action="confirm-remove-integration"]') as
        | HTMLElement
        | undefined;
    const conflictAlert = () =>
      el.shadowRoot?.querySelector('sl-alert[data-alert="remove-conflict"]') as
        | HTMLElement
        | undefined;

    await vi.waitFor(() => {
      expect(removeBtn()).toBeTruthy();
    });
    removeBtn()!.click();
    await vi.waitFor(() => {
      expect(dialog()!.hasAttribute('open')).toBe(true);
    });

    // First click triggers 409; dialog stays open showing bound counts.
    confirmBtn()!.click();
    await vi.waitFor(() => {
      expect(conflictAlert()).toBeTruthy();
    });
    expect(dialog()!.hasAttribute('open')).toBe(true);
    expect(conflictAlert()!.textContent ?? '').toContain('3 active conversation(s)');
    expect(conflictAlert()!.textContent ?? '').toContain('2 chat trigger source(s)');
    expect(confirmBtn()!.textContent?.trim()).toBe('Force Remove');
    expect(navEvents).toEqual([]);

    // Second click sends ?force=true and navigates to list.
    confirmBtn()!.click();
    await vi.waitFor(() => {
      expect(calls).toContain('DELETE /api/v1/admin/integrations/telegram?force=true');
      expect(navEvents).toEqual(['/admin/integrations/chat']);
    });
  });

  it('shows normal error message without Force Remove on non-force 409 (e.g. concurrent build lock)', async () => {
    const calls: string[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const parsed = new URL(url, 'http://localhost');
        const method = init?.method ?? 'GET';
        calls.push(`${method} ${parsed.pathname}${parsed.search}`);

        if (method === 'DELETE' && parsed.pathname === '/api/v1/admin/integrations/telegram') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                error: {
                  code: 'conflict',
                  message: 'a build is already in progress for this integration',
                },
              }),
              { status: 409, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              name: 'telegram',
              platform: 'telegram',
              self_managed: false,
              deployment_mode: 'plugin',
              disabled: false,
              settings: {},
              has_secrets: {},
              status: { connected: true, health: 'healthy' },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement(
      'scion-admin-integrations-chat'
    ) as ScionAdminIntegrationsChat;
    el.integrationName = 'telegram';
    document.body.appendChild(el);
    element = el;

    const removeBtn = () =>
      el.shadowRoot?.querySelector('sl-button[data-action="remove-integration"]') as
        | HTMLElement
        | undefined;
    const dialog = () =>
      el.shadowRoot?.querySelector('sl-dialog[data-dialog="remove-integration"]') as
        | HTMLElement
        | undefined;
    const confirmBtn = () =>
      el.shadowRoot?.querySelector('sl-button[data-action="confirm-remove-integration"]') as
        | HTMLElement
        | undefined;
    const conflictAlert = () =>
      el.shadowRoot?.querySelector('sl-alert[data-alert="remove-conflict"]') as
        | HTMLElement
        | undefined;
    const errorAlert = () =>
      el.shadowRoot?.querySelector('sl-alert[data-alert="remove-error"]') as
        | HTMLElement
        | undefined;

    await vi.waitFor(() => {
      expect(removeBtn()).toBeTruthy();
    });
    removeBtn()!.click();
    await vi.waitFor(() => {
      expect(dialog()!.hasAttribute('open')).toBe(true);
    });

    confirmBtn()!.click();
    await vi.waitFor(() => {
      expect(errorAlert()).toBeTruthy();
    });
    expect(errorAlert()!.textContent ?? '').toContain(
      'a build is already in progress for this integration'
    );
    expect(conflictAlert()).toBeNull();
    expect(confirmBtn()!.textContent?.trim()).toBe('Remove');
    expect(calls).not.toContain('DELETE /api/v1/admin/integrations/telegram?force=true');
  });
});
