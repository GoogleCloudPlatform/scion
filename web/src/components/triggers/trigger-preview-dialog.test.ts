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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';

import { apiFetch } from '../../client/api.js';
import './trigger-preview-dialog.js';
import type { ScionTriggerPreviewDialog } from './trigger-preview-dialog.js';

vi.mock('../../client/api.js', () => ({
  apiFetch: vi.fn(),
  extractApiError: vi.fn(async (res: Response, fallback: string) => {
    try {
      const body = (await res.json()) as { error?: { message?: string } };
      return body?.error?.message || fallback;
    } catch {
      return fallback;
    }
  }),
}));

const mockedApiFetch = vi.mocked(apiFetch);

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-trigger-preview-dialog', () => {
  let el: ScionTriggerPreviewDialog;

  beforeEach(() => {
    mockedApiFetch.mockReset();
    el = document.createElement('scion-trigger-preview-dialog') as ScionTriggerPreviewDialog;
    el.projectId = 'proj-1';
    el.sourceKind = 'webhook';
    el.sourceId = 'ep-1';
    el.sourceName = 'deploy-hook';
    document.body.appendChild(el);
  });

  afterEach(() => {
    el.remove();
    vi.restoreAllMocks();
  });

  it('loads endpoint samples on open, posts synthetic simulate, and renders match trace', async () => {
    mockedApiFetch
      .mockResolvedValueOnce(
        jsonResponse({
          id: 'ep-1',
          projectId: 'proj-1',
          name: 'deploy-hook',
          url: 'https://hub.example.com/api/v1/hooks/ep-1',
          auth: 'hmac',
          signatureMode: 'scion_v1',
          maxBodyBytes: 65536,
          replayWindowSeconds: 300,
          secretVersion: 1,
          configVersion: 1,
          status: 'active',
          receiveCount: 0,
          rejectCount: 0,
          createdAt: '2026-12-01T00:00:00Z',
          updatedAt: '2026-12-01T00:00:00Z',
          test: {
            live: false,
            samples: [
              {
                name: 'generic',
                title: 'Generic JSON',
                type: 'webhook.received',
                payload: { status: 'ok', commit: 'abc1234' },
              },
            ],
          },
        })
      )
      .mockResolvedValueOnce(
        jsonResponse({
          event: {
            type: 'webhook.received',
            source: { kind: 'webhook', id: 'ep-1' },
            synthetic: true,
          },
          candidates: [
            {
              trigger: { id: 'tr-1', name: 'deploy-rule', revision: 1, status: 'active' },
              types: { match: true },
              matched_through: '1/1',
              outcome: 'matched',
            },
          ],
          notes: [],
          budgetUsedMs: 2,
        })
      );

    el.open = true;
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(mockedApiFetch).toHaveBeenCalledTimes(1);
    });
    await el.updateComplete;

    // Contains zero experiment-flag text (ptone directive).
    expect(el.shadowRoot?.textContent ?? '').not.toContain('hub.triggers');
    expect(el.shadowRoot?.textContent ?? '').not.toContain('experiment');

    const runBtn = el.shadowRoot?.querySelector('[data-run-preview]') as HTMLElement | null;
    expect(runBtn).not.toBeNull();
    runBtn!.click();

    await vi.waitFor(() => {
      expect(mockedApiFetch).toHaveBeenCalledTimes(2);
    });
    await el.updateComplete;

    const [simUrl, simOpts] = mockedApiFetch.mock.calls[1];
    expect(simUrl).toBe('/api/v1/projects/proj-1/triggers/simulate');
    expect(simOpts?.method).toBe('POST');
    const sent = JSON.parse(simOpts?.body as string);
    expect(sent.source).toEqual({ kind: 'webhook', id: 'ep-1' });
    expect(sent.sample).toBe('generic');
    expect(sent.payload).toEqual({ status: 'ok', commit: 'abc1234' });

    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('scion-trigger-match-trace')).not.toBeNull();
    });
  });

  it('scopes simulate request to triggerIds when opened from Test rule', async () => {
    mockedApiFetch
      .mockResolvedValueOnce(
        jsonResponse({
          id: 'ep-1',
          projectId: 'proj-1',
          name: 'deploy-hook',
          test: { live: false, samples: [] },
        })
      )
      .mockResolvedValueOnce(
        jsonResponse({
          event: {
            type: 'webhook.received',
            source: { kind: 'webhook', id: 'ep-1' },
            synthetic: true,
          },
          candidates: [],
          budgetUsedMs: 1,
        })
      );

    el.triggerIds = ['tr-42'];
    el.triggerName = 'my-rule';
    el.open = true;
    await el.updateComplete;
    await vi.waitFor(() => expect(mockedApiFetch).toHaveBeenCalledTimes(1));
    await el.updateComplete;

    const runBtn = el.shadowRoot?.querySelector('[data-run-preview]') as HTMLElement;
    runBtn.click();
    await vi.waitFor(() => expect(mockedApiFetch).toHaveBeenCalledTimes(2));

    const sent = JSON.parse(mockedApiFetch.mock.calls[1][1]?.body as string);
    expect(sent.triggerIds).toEqual(['tr-42']);
  });

  it('rejects non-object JSON payload locally without calling simulate API', async () => {
    mockedApiFetch.mockResolvedValueOnce(
      jsonResponse({ id: 'ep-1', test: { live: false, samples: [] } })
    );
    el.open = true;
    await el.updateComplete;
    await vi.waitFor(() => expect(mockedApiFetch).toHaveBeenCalledTimes(1));
    await el.updateComplete;

    const textarea = el.shadowRoot?.querySelector('[data-preview-payload]') as HTMLTextAreaElement;
    textarea.value = '[1, 2, 3]';
    textarea.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    const runBtn = el.shadowRoot?.querySelector('[data-run-preview]') as HTMLElement;
    runBtn.click();
    await el.updateComplete;

    expect(mockedApiFetch).toHaveBeenCalledTimes(1);
    const errEl = el.shadowRoot?.querySelector('[data-preview-error]');
    expect(errEl?.textContent).toContain('JSON object');
  });

  it.each([
    {
      status: 413,
      serverMsg: 'Payload exceeds maximum size of 65536 bytes',
      wantText: 'Payload exceeds maximum size of 65536 bytes',
    },
    {
      status: 400,
      serverMsg: 'Invalid synthetic event payload',
      wantText: 'Invalid synthetic event payload',
    },
    {
      status: 429,
      serverMsg: 'Rate limit exceeded',
      wantText: 'Too many previews. Please wait a moment and try again.',
    },
    {
      status: 404,
      serverMsg: 'Webhook endpoint not found',
      wantText: 'Webhook endpoint not found',
    },
  ])(
    'handles HTTP $status from simulate without echoing payload sentinel to error, console, or toasts',
    async ({ status, serverMsg, wantText }) => {
      const sentinel = 'CANARY_PAYLOAD_SENTINEL_9790_NEVER_ECHO';
      const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
      const consoleWarnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
      const consoleLogSpy = vi.spyOn(console, 'log').mockImplementation(() => {});
      const toastSpy = vi.fn();
      window.addEventListener('scion-toast', toastSpy);

      try {
        mockedApiFetch
          .mockResolvedValueOnce(jsonResponse({ id: 'ep-1', test: { live: false, samples: [] } }))
          .mockResolvedValueOnce(jsonResponse({ error: { message: serverMsg } }, status));

        el.open = true;
        await el.updateComplete;
        await vi.waitFor(() => expect(mockedApiFetch).toHaveBeenCalledTimes(1));
        await el.updateComplete;

        const textarea = el.shadowRoot?.querySelector(
          '[data-preview-payload]'
        ) as HTMLTextAreaElement;
        textarea.value = JSON.stringify({ secret: sentinel });
        textarea.dispatchEvent(new Event('sl-input'));
        await el.updateComplete;

        const runBtn = el.shadowRoot?.querySelector('[data-run-preview]') as HTMLElement & {
          disabled?: boolean;
        };
        runBtn.click();

        await vi.waitFor(async () => {
          await el.updateComplete;
          const errEl = el.shadowRoot?.querySelector('[data-preview-error]');
          expect(errEl?.textContent).toContain(wantText);
        });

        const errText = el.shadowRoot?.querySelector('[data-preview-error]')?.textContent ?? '';
        expect(errText).not.toContain(sentinel);

        if (status === 429) {
          expect(runBtn.hasAttribute('disabled')).toBe(true);
        }

        for (const spy of [consoleErrorSpy, consoleWarnSpy, consoleLogSpy]) {
          for (const call of spy.mock.calls) {
            expect(call.map(String).join(' ')).not.toContain(sentinel);
          }
        }
        expect(toastSpy).not.toHaveBeenCalled();
      } finally {
        window.removeEventListener('scion-toast', toastSpy);
      }
    }
  );

  it('ignores stale loadSamples responses when reopened for another endpoint', async () => {
    let resolveFirst!: (res: Response) => void;
    let resolveSecond!: (res: Response) => void;
    const firstPromise = new Promise<Response>((r) => {
      resolveFirst = r;
    });
    const secondPromise = new Promise<Response>((r) => {
      resolveSecond = r;
    });

    mockedApiFetch.mockReturnValueOnce(firstPromise).mockReturnValueOnce(secondPromise);

    el.sourceId = 'ep-first';
    el.open = true;
    await el.updateComplete;
    await vi.waitFor(() => expect(mockedApiFetch).toHaveBeenCalledTimes(1));

    // Switch to a second endpoint before the first GET resolves.
    el.sourceId = 'ep-second';
    await el.updateComplete;
    await vi.waitFor(() => expect(mockedApiFetch).toHaveBeenCalledTimes(2));

    // Second response arrives first.
    resolveSecond(
      jsonResponse({
        id: 'ep-second',
        test: {
          live: false,
          samples: [
            {
              name: 'second-sample',
              title: 'Second Sample',
              type: 'webhook.second',
              payload: { from: 'second' },
            },
          ],
        },
      })
    );
    await vi.waitFor(async () => {
      await el.updateComplete;
      const typeInput = el.shadowRoot?.querySelector('[data-preview-type]') as HTMLInputElement;
      expect(typeInput?.value).toBe('webhook.second');
    });

    // Stale first response arrives later and must not overwrite the second endpoint's state.
    resolveFirst(
      jsonResponse({
        id: 'ep-first',
        test: {
          live: false,
          samples: [
            {
              name: 'first-sample',
              title: 'First Sample',
              type: 'webhook.first',
              payload: { from: 'first' },
            },
          ],
        },
      })
    );
    await new Promise((r) => setTimeout(r, 15));
    await el.updateComplete;

    const typeInput = el.shadowRoot?.querySelector('[data-preview-type]') as HTMLInputElement;
    expect(typeInput?.value).toBe('webhook.second');
  });
});
