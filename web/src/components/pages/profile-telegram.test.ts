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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import QRCode from 'qrcode';
import type { ScionPageProfileTelegram } from './profile-telegram.js';

describe('scion-page-profile-telegram', () => {
  beforeAll(async () => {
    await import('./profile-telegram.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    window.history.replaceState({}, '', '/profile/telegram');
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('renders manual linking instructions, QR code link, and submits POST /api/v1/telegram/link/verify', async () => {
    window.history.replaceState({}, '', '/profile/telegram');
    const fetchMock = vi.fn(
      (_url: string | URL | Request, _init?: RequestInit): Promise<Response> =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              status: 'confirmed',
              telegramUserId: '123456',
              user: { id: 'u1', email: 'alice@example.com' },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        )
    );
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-profile-telegram') as ScionPageProfileTelegram;
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot!.textContent).toContain('/register');
    expect(fetchMock).not.toHaveBeenCalled();

    const input = el.shadowRoot!.querySelector('sl-input') as HTMLElement & { value: string };
    expect(input).not.toBeNull();
    input.value = 'ab-12c9';
    input.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(input.value).toBe('AB12C9');

    // QR code / registration link stays intact on the manual form.
    await vi.waitFor(() => {
      const regLink = el.shadowRoot!.querySelector('.registration-link a') as HTMLAnchorElement;
      expect(regLink).not.toBeNull();
      expect(regLink.getAttribute('href')).toContain('/profile/telegram?code=AB12C9');
    });

    const form = el.shadowRoot!.querySelector('form.code-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.result-success')).not.toBeNull();
    });

    expect(fetchMock).toHaveBeenCalledWith(
      '/api/v1/telegram/link/verify',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ code: 'AB12C9' }),
      })
    );
    expect(el.shadowRoot!.querySelector('.result-success')!.textContent).toContain(
      'Telegram account linked successfully!'
    );
  });

  it('pre-fills ?code= without auto-submitting on mount and ignores spoofable ?user_name=', async () => {
    window.history.replaceState({}, '', '/profile/telegram?code=xy78z2&user_name=spoofed_handle');
    const fetchMock = vi.fn(
      (_url: string | URL | Request, _init?: RequestInit): Promise<Response> =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              status: 'confirmed',
              telegramUserId: '123456',
              user: { id: 'u1', email: 'alice@example.com' },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        )
    );
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-profile-telegram') as ScionPageProfileTelegram;
    document.body.appendChild(el);
    await el.updateComplete;

    // Must NOT auto-submit on GET navigation (prevents cross-site link-jacking).
    expect(fetchMock).not.toHaveBeenCalled();
    // Must NOT display untrusted ?user_name= query param.
    expect(el.shadowRoot!.textContent).not.toContain('spoofed_handle');
    // Must pre-fill sanitized code and show explicit confirmation prompt.
    const input = el.shadowRoot!.querySelector('sl-input') as HTMLElement & { value: string };
    expect(input).not.toBeNull();
    expect(input.value).toBe('XY78Z2');
    expect(el.shadowRoot!.querySelector('.confirm-notice')).not.toBeNull();

    // User clicks submit to confirm.
    const form = el.shadowRoot!.querySelector('form.code-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.result-success')).not.toBeNull();
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledWith(
      '/api/v1/telegram/link/verify',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ code: 'XY78Z2' }),
      })
    );
  });

  it('parses Hub error envelope on failure and keeps the form usable for retry', async () => {
    window.history.replaceState({}, '', '/profile/telegram?code=BAD999');
    const fetchMock = vi
      .fn<(_url: string | URL | Request, _init?: RequestInit) => Promise<Response>>()
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            error: { code: 'not_found', message: 'code has expired' },
          }),
          { status: 410, headers: { 'Content-Type': 'application/json' } }
        )
      )
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            error: { code: 'rate_limited', message: 'too many verify attempts, try again later' },
          }),
          { status: 429, headers: { 'Content-Type': 'application/json' } }
        )
      );
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-profile-telegram') as ScionPageProfileTelegram;
    document.body.appendChild(el);
    await el.updateComplete;

    expect(fetchMock).not.toHaveBeenCalled();

    const form = el.shadowRoot!.querySelector('form.code-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.result-error')!.textContent).toContain(
        'code has expired'
      );
    });

    const input = el.shadowRoot!.querySelector('sl-input') as HTMLElement & { value: string };
    expect(input).not.toBeNull();
    input.value = 'NEW456';
    input.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.result-error')!.textContent).toContain(
        'too many verify attempts, try again later'
      );
    });

    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(fetchMock).toHaveBeenLastCalledWith(
      '/api/v1/telegram/link/verify',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ code: 'NEW456' }),
      })
    );
  });

  it('ignores re-entrant submit while a verification request is already in flight', async () => {
    window.history.replaceState({}, '', '/profile/telegram?code=DBL123');
    let resolveFetch!: (resp: Response) => void;
    const fetchMock = vi.fn(
      (_url: string | URL | Request, _init?: RequestInit): Promise<Response> =>
        new Promise<Response>((resolve) => {
          resolveFetch = resolve;
        })
    );
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-profile-telegram') as ScionPageProfileTelegram;
    document.body.appendChild(el);
    await el.updateComplete;

    const form = el.shadowRoot!.querySelector('form.code-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    form.dispatchEvent(new Event('submit', { cancelable: true }));

    expect(fetchMock).toHaveBeenCalledTimes(1);

    resolveFetch(
      new Response(JSON.stringify({ status: 'confirmed' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.result-success')).not.toBeNull();
    });
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it('treats an empty 200 response body as success without tripping the error handler', async () => {
    window.history.replaceState({}, '', '/profile/telegram?code=EMP200');
    const fetchMock = vi.fn(
      (_url: string | URL | Request, _init?: RequestInit): Promise<Response> =>
        Promise.resolve(new Response(null, { status: 200 }))
    );
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-profile-telegram') as ScionPageProfileTelegram;
    document.body.appendChild(el);
    await el.updateComplete;

    const form = el.shadowRoot!.querySelector('form.code-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.result-success')).not.toBeNull();
    });
    expect(el.shadowRoot!.querySelector('.result-error')).toBeNull();
  });

  it('does not show confirm-notice for short/non-alphanumeric ?code= and keeps submit disabled', async () => {
    window.history.replaceState({}, '', '/profile/telegram?code=ab!1');
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-profile-telegram') as ScionPageProfileTelegram;
    document.body.appendChild(el);
    await el.updateComplete;

    expect(fetchMock).not.toHaveBeenCalled();
    const input = el.shadowRoot!.querySelector('sl-input') as HTMLElement & { value: string };
    expect(input.value).toBe('AB1');
    expect(input.getAttribute('label')).toBe('6-character verification code');
    expect(el.shadowRoot!.querySelector('.confirm-notice')).toBeNull();
    const button = el.shadowRoot!.querySelector('sl-button[type="submit"]') as HTMLElement;
    expect(button.hasAttribute('disabled')).toBe(true);
  });

  it('clears confirm-notice and stale error banner when the user edits the code input', async () => {
    window.history.replaceState({}, '', '/profile/telegram?code=PRE123');
    const fetchMock = vi.fn(
      (_url: string | URL | Request, _init?: RequestInit): Promise<Response> =>
        Promise.resolve(
          new Response(JSON.stringify({ error: { code: 'not_found', message: 'bad code' } }), {
            status: 404,
            headers: { 'Content-Type': 'application/json' },
          })
        )
    );
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-profile-telegram') as ScionPageProfileTelegram;
    document.body.appendChild(el);
    await el.updateComplete;

    const notice = el.shadowRoot!.querySelector('.confirm-notice');
    expect(notice?.getAttribute('role')).toBe('status');

    const input = el.shadowRoot!.querySelector('sl-input') as HTMLElement & { value: string };
    input.value = 'ABC123';
    input.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.confirm-notice')).toBeNull();

    const form = el.shadowRoot!.querySelector('form.code-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      const errBanner = el.shadowRoot!.querySelector('.result-error');
      expect(errBanner).not.toBeNull();
      expect(errBanner!.getAttribute('role')).toBe('alert');
    });

    input.value = 'ABC12';
    input.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.result-error')).toBeNull();
  });

  it('validates short code on submit without calling fetch and handles rejected network fetch', async () => {
    window.history.replaceState({}, '', '/profile/telegram');
    const fetchMock = vi.fn().mockRejectedValueOnce(new TypeError('network down'));
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-profile-telegram') as ScionPageProfileTelegram;
    document.body.appendChild(el);
    await el.updateComplete;

    const input = el.shadowRoot!.querySelector('sl-input') as HTMLElement & { value: string };
    input.value = 'ABC';
    input.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    const form = el.shadowRoot!.querySelector('form.code-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await el.updateComplete;

    expect(fetchMock).not.toHaveBeenCalled();
    const shortErr = el.shadowRoot!.querySelector('.result-error');
    expect(shortErr?.getAttribute('role')).toBe('alert');
    expect(shortErr?.textContent).toContain('Please enter the full 6-character code.');

    input.value = 'NET123';
    input.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      const netErr = el.shadowRoot!.querySelector('.result-error');
      expect(netErr?.getAttribute('role')).toBe('alert');
      expect(netErr?.textContent).toContain('Failed to connect to the server. Please try again.');
    });

    const icons = [...el.shadowRoot!.querySelectorAll('sl-icon')];
    expect(icons.length).toBeGreaterThan(0);
    for (const icon of icons) {
      expect(icon.getAttribute('aria-hidden')).toBe('true');
    }
  });

  it('degrades gracefully when QRCode.toDataURL rejects while keeping the form functional', async () => {
    window.history.replaceState({}, '', '/profile/telegram?code=QRF123');
    vi.spyOn(QRCode, 'toDataURL').mockRejectedValue(new Error('canvas unavailable'));
    const fetchMock = vi.fn(
      (_url: string | URL | Request, _init?: RequestInit): Promise<Response> =>
        Promise.resolve(
          new Response(JSON.stringify({ status: 'confirmed' }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        )
    );
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-profile-telegram') as ScionPageProfileTelegram;
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('.qr-section')).toBeNull();
    const form = el.shadowRoot!.querySelector('form.code-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));

    await vi.waitFor(() => {
      const okBanner = el.shadowRoot!.querySelector('.result-success');
      expect(okBanner).not.toBeNull();
      expect(okBanner!.getAttribute('role')).toBe('status');
    });
  });
});
