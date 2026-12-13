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
import { html } from 'lit';

import { apiFetch } from '../../client/api.js';
import './trigger-preview-dialog.js';
import type { ScionTriggerPreviewDialog } from './trigger-preview-dialog.js';
import {
  clearSourceExtensionsForTests,
  getSourceTest,
  registerSourceTest,
} from './source-extensions.js';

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
    clearSourceExtensionsForTests();
    el = document.createElement('scion-trigger-preview-dialog') as ScionTriggerPreviewDialog;
    el.projectId = 'proj-1';
    el.sourceKind = 'webhook';
    el.sourceId = 'ep-1';
    el.sourceName = 'deploy-hook';
    document.body.appendChild(el);
  });

  afterEach(() => {
    el.remove();
    clearSourceExtensionsForTests();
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

  it('registers and resolves SourceTestRegistration via source-extensions', () => {
    registerSourceTest('webhook', {
      live: false,
      render: () => html`<div>webhook test</div>`,
    });
    const reg = getSourceTest('webhook');
    expect(reg).toBeDefined();
    expect(reg?.live).toBe(false);
  });
});
