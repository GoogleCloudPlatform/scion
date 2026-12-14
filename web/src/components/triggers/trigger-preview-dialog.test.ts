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

  it('runs dry-run confirm flow, posts confirm:true to test-send, and polls live result with TEST badge', async () => {
    const calls: Array<{ url: string; method: string; body?: unknown }> = [];
    mockedApiFetch.mockImplementation((url: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET';
      const rawBody = typeof init?.body === 'string' ? init.body : undefined;
      const body: unknown = rawBody ? JSON.parse(rawBody) : undefined;
      calls.push({ url, method, body });

      if (method === 'GET' && url.includes('/webhook-endpoints/ep-live')) {
        return Promise.resolve(
          jsonResponse({
            id: 'ep-live',
            test: {
              live: true,
              samples: [
                {
                  name: 'generic',
                  title: 'Generic JSON',
                  type: 'webhook.received',
                  payload: { status: 'ok' },
                },
              ],
            },
          })
        );
      }
      if (method === 'POST' && url.includes('/triggers/simulate')) {
        return Promise.resolve(
          jsonResponse({
            event: {
              type: 'webhook.received',
              source: { kind: 'webhook', id: 'ep-live' },
              synthetic: true,
            },
            candidates: [
              {
                trigger: { id: 'tr-1', name: 'Deploy Rule', revision: 1, status: 'active' },
                types: { match: true },
                outcome: 'matched',
                actions: [
                  {
                    index: 0,
                    type: 'dispatch_agent',
                    validate: 'ok',
                    authority: 'ok',
                    note: 'would create agent from template default',
                  },
                ],
              },
            ],
            budgetUsedMs: 2,
          })
        );
      }
      if (method === 'POST' && url.includes('/webhook-endpoints/ep-live/test-send')) {
        return Promise.resolve(jsonResponse({ eventId: 'ev-live-9790', status: 'queued' }, 202));
      }
      if (method === 'GET' && url.includes('/trigger-events/ev-live-9790')) {
        return Promise.resolve(
          jsonResponse({
            id: 'ev-live-9790',
            projectId: 'proj-1',
            source: { kind: 'webhook', id: 'ep-live' },
            type: 'webhook.received',
            subject: 'webhook:ep-live',
            dedupKey: 'test-uuid',
            attributes: { test: 'true', test_by: 'user:u1', remote_ip: 'internal' },
            payloadBytes: 15,
            status: 'processed',
            matchCount: 1,
            fireCount: 1,
            occurredAt: '2026-12-14T16:00:00Z',
            receivedAt: '2026-12-14T16:00:00Z',
            createdAt: '2026-12-14T16:00:00Z',
          })
        );
      }
      if (method === 'GET' && url.includes('/trigger-fires?eventId=ev-live-9790')) {
        return Promise.resolve(
          jsonResponse({
            fires: [
              {
                id: 'fire-live-1',
                triggerId: 'tr-1',
                eventId: 'ev-live-9790',
                projectId: 'proj-1',
                actionType: 'dispatch_agent',
                status: 'fired',
                test: true,
                startedAt: '2026-12-14T16:00:00Z',
              },
            ],
            totalCount: 1,
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    el.sourceId = 'ep-live';
    el.open = true;
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-send-live-test]')).not.toBeNull();
    });

    // Click Send Live Test -> runs simulate and shows confirm panel with concrete effects.
    (el.shadowRoot?.querySelector('[data-send-live-test]') as HTMLElement).click();
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).not.toBeNull();
    });
    const confirmText =
      el.shadowRoot?.querySelector('[data-live-confirm-effects]')?.textContent ?? '';
    expect(confirmText).toContain('would create agent from template default (Deploy Rule)');
    expect(calls.some((c) => c.url.includes('/test-send'))).toBe(false);

    // Click Confirm & Send -> posts confirm:true and polls event + fires.
    (el.shadowRoot?.querySelector('[data-confirm-live-send]') as HTMLElement).click();
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-live-send-fires]')).not.toBeNull();
    });

    const testSendCall = calls.find((c) => c.url.includes('/test-send'));
    expect(testSendCall?.method).toBe('POST');
    expect((testSendCall?.body as Record<string, unknown>)?.['confirm']).toBe(true);
    const liveResultText =
      el.shadowRoot?.querySelector('[data-live-send-result]')?.textContent ?? '';
    expect(liveResultText).toContain('TEST');
    expect(liveResultText).toContain('dispatch_agent');
    expect(liveResultText).toContain('fired');
    // Zero feature-gate text in DOM.
    expect(el.shadowRoot?.textContent ?? '').not.toContain('hub.triggers');
  });

  it('hides Send Live Test button when ep.test.live is false or in rule-editor mode', async () => {
    mockedApiFetch
      .mockResolvedValueOnce(
        jsonResponse({
          id: 'ep-nolive',
          test: {
            live: false,
            samples: [
              {
                name: 'generic',
                title: 'Generic JSON',
                type: 'webhook.received',
                payload: { status: 'nolive' },
              },
            ],
          },
        })
      )
      .mockResolvedValueOnce(
        jsonResponse({
          id: 'ep-live',
          test: {
            live: true,
            samples: [
              {
                name: 'generic',
                title: 'Generic JSON',
                type: 'webhook.received',
                payload: { status: 'live' },
              },
            ],
          },
        })
      )
      .mockResolvedValueOnce(
        jsonResponse({
          id: 'ep-live-rule',
          test: {
            live: true,
            samples: [
              {
                name: 'generic',
                title: 'Generic JSON',
                type: 'webhook.received',
                payload: { status: 'rule' },
              },
            ],
          },
        })
      );

    // 1. ep.test.live === false: wait for load to settle before asserting button is absent.
    el.sourceId = 'ep-nolive';
    el.open = true;
    await vi.waitFor(async () => {
      await el.updateComplete;
      const runBtn = el.shadowRoot?.querySelector('[data-run-preview]');
      const payload = el.shadowRoot?.querySelector(
        '[data-preview-payload]'
      ) as HTMLTextAreaElement | null;
      expect(runBtn?.hasAttribute('disabled')).toBe(false);
      expect(payload?.value).toContain('"nolive"');
    });
    expect(el.shadowRoot?.querySelector('[data-send-live-test]')).toBeNull();

    // 2. Positive control: ep.test.live === true without triggerIds shows the button.
    el.sourceId = 'ep-live';
    await vi.waitFor(async () => {
      await el.updateComplete;
      const runBtn = el.shadowRoot?.querySelector('[data-run-preview]');
      const payload = el.shadowRoot?.querySelector(
        '[data-preview-payload]'
      ) as HTMLTextAreaElement | null;
      expect(runBtn?.hasAttribute('disabled')).toBe(false);
      expect(payload?.value).toContain('"live"');
    });
    expect(el.shadowRoot?.querySelector('[data-send-live-test]')).not.toBeNull();

    // 3. Rule-editor mode: ep.test.live === true with triggerIds hides the button.
    el.triggerIds = ['tr-1'];
    el.sourceId = 'ep-live-rule';
    await vi.waitFor(async () => {
      await el.updateComplete;
      const runBtn = el.shadowRoot?.querySelector('[data-run-preview]');
      const payload = el.shadowRoot?.querySelector(
        '[data-preview-payload]'
      ) as HTMLTextAreaElement | null;
      expect(runBtn?.hasAttribute('disabled')).toBe(false);
      expect(payload?.value).toContain('"rule"');
    });
    expect(el.shadowRoot?.querySelector('[data-send-live-test]')).toBeNull();
  });

  it('invalidates confirm panel when payload, type, subject, or sample changes', async () => {
    const calls: Array<{ url: string; method: string }> = [];
    mockedApiFetch.mockImplementation((url: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET';
      calls.push({ url, method });
      if (method === 'GET' && url.includes('/webhook-endpoints/ep-live')) {
        return Promise.resolve(
          jsonResponse({
            id: 'ep-live',
            test: {
              live: true,
              samples: [
                {
                  name: 'generic',
                  title: 'Generic JSON',
                  type: 'webhook.received',
                  payload: { status: 'ok' },
                },
                {
                  name: 'deploy',
                  title: 'Deploy event',
                  type: 'deploy.started',
                  subject: 'svc/api',
                  payload: { env: 'prod' },
                },
              ],
            },
          })
        );
      }
      if (method === 'POST' && url.includes('/triggers/simulate')) {
        return Promise.resolve(
          jsonResponse({
            event: {
              type: 'webhook.received',
              source: { kind: 'webhook', id: 'ep-live' },
              synthetic: true,
            },
            candidates: [],
            budgetUsedMs: 1,
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    el.sourceId = 'ep-live';
    el.open = true;
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-send-live-test]')).not.toBeNull();
    });

    const openConfirm = async () => {
      (el.shadowRoot?.querySelector('[data-send-live-test]') as HTMLElement).click();
      await vi.waitFor(async () => {
        await el.updateComplete;
        expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).not.toBeNull();
      });
    };

    // Editing payload invalidates confirm.
    await openConfirm();
    const payload = el.shadowRoot?.querySelector('[data-preview-payload]') as HTMLTextAreaElement;
    payload.value = '{"status":"edited"}';
    payload.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).toBeNull();

    // Editing event type invalidates confirm.
    await openConfirm();
    const typeInput = el.shadowRoot?.querySelector('[data-preview-type]') as HTMLInputElement;
    typeInput.value = 'webhook.changed';
    typeInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).toBeNull();

    // Editing subject invalidates confirm.
    await openConfirm();
    const subjectInput = el.shadowRoot?.querySelector('[data-preview-subject]') as HTMLInputElement;
    subjectInput.value = 'svc/other';
    subjectInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).toBeNull();

    // Switching sample invalidates confirm.
    await openConfirm();
    const sampleSelect = el.shadowRoot?.querySelector(
      '[data-preview-sample-select]'
    ) as HTMLSelectElement;
    sampleSelect.value = 'deploy';
    sampleSelect.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).toBeNull();

    expect(calls.some((c) => c.url.includes('/test-send'))).toBe(false);
  });

  it('resets liveSupported when dialog reopens for a non-webhook source or failed endpoint fetch', async () => {
    mockedApiFetch
      .mockResolvedValueOnce(
        jsonResponse({
          id: 'ep-live',
          test: { live: true, samples: [] },
        })
      )
      .mockResolvedValueOnce(
        jsonResponse({
          id: 'ep-live-2',
          test: { live: true, samples: [] },
        })
      )
      .mockResolvedValueOnce(jsonResponse({ error: { message: 'Endpoint fetch failed' } }, 500));

    el.sourceId = 'ep-live';
    el.open = true;
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-send-live-test]')).not.toBeNull();
    });

    // Close and reopen for a non-webhook source: liveSupported must reset to false.
    el.open = false;
    await el.updateComplete;
    el.sourceKind = 'github';
    el.open = true;
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-send-live-test]')).toBeNull();

    // Reopen for a live webhook endpoint, then switch to one whose GET fails.
    el.open = false;
    await el.updateComplete;
    el.sourceKind = 'webhook';
    el.sourceId = 'ep-live-2';
    el.open = true;
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-send-live-test]')).not.toBeNull();
    });

    el.sourceId = 'ep-error';
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-preview-error]')?.textContent).toContain(
        'Endpoint fetch failed'
      );
    });
    expect(el.shadowRoot?.querySelector('[data-send-live-test]')).toBeNull();
  });

  it.each([
    {
      label: 'HTTP 500 error',
      responder: () =>
        Promise.resolve(jsonResponse({ error: { message: 'Endpoint failure' } }, 500)),
      wantError: 'Endpoint failure',
    },
    {
      label: 'HTTP 429 rate limit',
      responder: () =>
        Promise.resolve(jsonResponse({ error: { message: 'Rate limit exceeded' } }, 429)),
      wantError: 'Rate limit exceeded',
    },
    {
      label: 'rejected fetch',
      responder: () => Promise.reject(new Error('network down')),
      wantError: 'network down',
    },
  ])(
    'keeps confirm panel open and re-enables Confirm on test-send $label',
    async ({ responder, wantError }) => {
      mockedApiFetch.mockImplementation((url: string, init?: RequestInit) => {
        const method = init?.method ?? 'GET';
        if (method === 'GET' && url.includes('/webhook-endpoints/ep-live')) {
          return Promise.resolve(
            jsonResponse({ id: 'ep-live', test: { live: true, samples: [] } })
          );
        }
        if (method === 'POST' && url.includes('/triggers/simulate')) {
          return Promise.resolve(
            jsonResponse({
              event: {
                type: 'webhook.received',
                source: { kind: 'webhook', id: 'ep-live' },
                synthetic: true,
              },
              candidates: [],
              budgetUsedMs: 1,
            })
          );
        }
        if (method === 'POST' && url.includes('/test-send')) {
          return responder();
        }
        return Promise.resolve(jsonResponse({}, 404));
      });

      el.sourceId = 'ep-live';
      el.open = true;
      await vi.waitFor(async () => {
        await el.updateComplete;
        expect(el.shadowRoot?.querySelector('[data-send-live-test]')).not.toBeNull();
      });

      (el.shadowRoot?.querySelector('[data-send-live-test]') as HTMLElement).click();
      await vi.waitFor(async () => {
        await el.updateComplete;
        expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).not.toBeNull();
      });

      (el.shadowRoot?.querySelector('[data-confirm-live-send]') as HTMLElement).click();
      await vi.waitFor(async () => {
        await el.updateComplete;
        expect(el.shadowRoot?.querySelector('[data-preview-error]')?.textContent).toContain(
          wantError
        );
      });

      expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).not.toBeNull();
      const confirmBtn = el.shadowRoot?.querySelector('[data-confirm-live-send]');
      expect(confirmBtn?.hasAttribute('disabled')).toBe(false);
    }
  );

  it('dismisses confirm panel on Cancel without calling test-send', async () => {
    const calls: Array<{ url: string; method: string }> = [];
    mockedApiFetch.mockImplementation((url: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET';
      calls.push({ url, method });
      if (method === 'GET' && url.includes('/webhook-endpoints/ep-live')) {
        return Promise.resolve(jsonResponse({ id: 'ep-live', test: { live: true, samples: [] } }));
      }
      if (method === 'POST' && url.includes('/triggers/simulate')) {
        return Promise.resolve(
          jsonResponse({
            event: {
              type: 'webhook.received',
              source: { kind: 'webhook', id: 'ep-live' },
              synthetic: true,
            },
            candidates: [],
            budgetUsedMs: 1,
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    el.sourceId = 'ep-live';
    el.open = true;
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-send-live-test]')).not.toBeNull();
    });

    (el.shadowRoot?.querySelector('[data-send-live-test]') as HTMLElement).click();
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).not.toBeNull();
    });

    (el.shadowRoot?.querySelector('[data-cancel-live-send]') as HTMLElement).click();
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).toBeNull();
    expect(calls.some((c) => c.url.includes('/test-send'))).toBe(false);
  });

  it('prevents double submit when Confirm & Send is clicked twice while in flight', async () => {
    let resolveTestSend!: (res: Response) => void;
    let testSendCalls = 0;
    mockedApiFetch.mockImplementation((url: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET';
      if (method === 'GET' && url.includes('/webhook-endpoints/ep-live')) {
        return Promise.resolve(jsonResponse({ id: 'ep-live', test: { live: true, samples: [] } }));
      }
      if (method === 'POST' && url.includes('/triggers/simulate')) {
        return Promise.resolve(
          jsonResponse({
            event: {
              type: 'webhook.received',
              source: { kind: 'webhook', id: 'ep-live' },
              synthetic: true,
            },
            candidates: [],
            budgetUsedMs: 1,
          })
        );
      }
      if (method === 'POST' && url.includes('/test-send')) {
        testSendCalls++;
        return new Promise<Response>((r) => {
          resolveTestSend = r;
        });
      }
      if (method === 'GET' && url.includes('/trigger-events/ev-dedup')) {
        return Promise.resolve(jsonResponse({ id: 'ev-dedup', status: 'processed' }));
      }
      if (method === 'GET' && url.includes('/trigger-fires?eventId=ev-dedup')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    el.sourceId = 'ep-live';
    el.open = true;
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-send-live-test]')).not.toBeNull();
    });

    (el.shadowRoot?.querySelector('[data-send-live-test]') as HTMLElement).click();
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-live-confirm-panel]')).not.toBeNull();
    });

    const confirmBtn = el.shadowRoot?.querySelector('[data-confirm-live-send]') as HTMLElement;
    confirmBtn.click();
    confirmBtn.click();
    await el.updateComplete;

    expect(testSendCalls).toBe(1);
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);

    resolveTestSend(jsonResponse({ eventId: 'ev-dedup', status: 'queued' }, 202));
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-live-send-result]')).not.toBeNull();
    });
    expect(testSendCalls).toBe(1);
  });
});
