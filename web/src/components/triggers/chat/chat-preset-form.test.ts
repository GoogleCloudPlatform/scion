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

import { afterEach, describe, expect, it, vi } from 'vitest';
import type { FormAuthoringOutput } from '../source-extensions.js';
import './chat-preset-form.js';
import type { ScionChatPresetForm } from './chat-preset-form.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const CHAT_PRESET_CATALOG = [
  {
    id: 'chat.content_router',
    source: 'chat',
    version: 1,
    title: 'Chat Content Router',
    description:
      'Route messages matching a regular expression from bound group conversations to an agent.',
    fields: [
      {
        name: 'pattern',
        type: 'string',
        required: true,
        help: 'RE2 regular expression matched against event.message.body.',
      },
      {
        name: 'conversation_id',
        type: 'string',
        required: false,
        help: 'Optional bound conversation UUID.',
      },
      {
        name: 'event_type',
        type: 'enum',
        enum: ['chat.message.text', 'chat.message.*'],
        default: 'chat.message.text',
        required: false,
        help: 'Chat event type filter.',
      },
      {
        name: 'subject_mode',
        type: 'enum',
        enum: ['reuse', 'skip', 'new'],
        default: 'reuse',
        required: false,
        help: 'Subject concurrency policy.',
      },
    ],
    action_kinds: ['message', 'dispatch_agent'],
  },
];

describe('<scion-chat-preset-form>', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('loads chat.content_router from /api/v1/trigger-presets?source=chat and compiles valid fields', async () => {
    const compiledPayload = {
      match: {
        types: ['chat.message.text'],
        rules: [{ dialect: 'cel', expr: 'event.message.body.matches("deploy")' }],
      },
      subject: { mode: 'reuse', expr: 'event.subject' },
      form: {
        preset: 'chat.content_router',
        version: 1,
        fields: {
          pattern: 'deploy',
          event_type: 'chat.message.text',
          subject_mode: 'reuse',
        },
      },
      suggested_action: {
        type: 'message',
        message: 'Matched chat message in ${event.subject}',
        wake: true,
      },
    };

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const p = new URL(url, 'http://localhost').pathname + new URL(url, 'http://localhost').search;
      if (p === '/api/v1/trigger-presets?source=chat') {
        return Promise.resolve(jsonResponse(CHAT_PRESET_CATALOG));
      }
      if (p === '/api/v1/trigger-presets/compile' && init?.method === 'POST') {
        return Promise.resolve(jsonResponse(compiledPayload));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const outputs: FormAuthoringOutput[] = [];
    const el = document.createElement('scion-chat-preset-form') as ScionChatPresetForm;
    el.projectId = 'proj-chat';
    el.compileDebounceMs = 0;
    el.onFormChange = (out) => outputs.push(out);
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="chat-preset-form"]')).not.toBeNull();
    });

    // Initially invalid because required `pattern` is empty.
    expect(outputs.length).toBeGreaterThan(0);
    expect(outputs[outputs.length - 1].valid).toBe(false);

    // Enter a pattern and verify compile POST fires and emits valid FormAuthoringOutput.
    const patternInput = el.shadowRoot?.querySelector(
      '[data-chat-preset-field="pattern"] sl-input'
    ) as HTMLInputElement | null;
    expect(patternInput).not.toBeNull();
    patternInput!.value = 'deploy';
    patternInput!.dispatchEvent(new Event('sl-input', { bubbles: true }));

    await vi.waitFor(() => {
      expect(outputs[outputs.length - 1]?.valid).toBe(true);
    });

    const last = outputs[outputs.length - 1];
    expect(last.types).toEqual(['chat.message.text']);
    expect(last.rules).toEqual([{ dialect: 'cel', expr: 'event.message.body.matches("deploy")' }]);
    expect(last.subject).toEqual({ mode: 'reuse', expr: 'event.subject' });
    expect(fetchSpy).toHaveBeenCalledWith(
      expect.stringContaining('/api/v1/trigger-presets/compile'),
      expect.objectContaining({ method: 'POST' })
    );
  });

  it('emits valid: false when /api/v1/trigger-presets?source=chat returns 404', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({ error: { message: 'not found' } }, 404)
    );

    const outputs: FormAuthoringOutput[] = [];
    const el = document.createElement('scion-chat-preset-form') as ScionChatPresetForm;
    el.projectId = 'proj-chat';
    el.onFormChange = (out) => outputs.push(out);
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="chat-preset-form-empty"]')).not.toBeNull();
    });
    expect(outputs[outputs.length - 1]?.valid).toBe(false);
  });

  it('preserves leading and trailing spaces in pattern while trimming conversation_id', async () => {
    const compileBodies: Array<{ preset: string; fields: Record<string, unknown> }> = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const p = new URL(url, 'http://localhost').pathname + new URL(url, 'http://localhost').search;
      if (p === '/api/v1/trigger-presets?source=chat') {
        return Promise.resolve(jsonResponse(CHAT_PRESET_CATALOG));
      }
      if (p === '/api/v1/trigger-presets/compile' && init?.method === 'POST') {
        expect(typeof init.body).toBe('string');
        compileBodies.push(JSON.parse(init.body as string));
        return Promise.resolve(
          jsonResponse({
            match: {
              types: ['chat.message.text'],
              rules: [{ dialect: 'cel', expr: 'event.message.body.matches("  deploy prod  ")' }],
            },
            subject: { mode: 'reuse', expr: 'event.subject' },
            form: {
              preset: 'chat.content_router',
              version: 1,
              fields: {
                pattern: '  deploy prod  ',
                conversation_id: '11111111-1111-1111-1111-111111111111',
                event_type: 'chat.message.text',
                subject_mode: 'reuse',
              },
            },
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = document.createElement('scion-chat-preset-form') as ScionChatPresetForm;
    el.projectId = 'proj-chat';
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="chat-preset-form"]')).not.toBeNull();
    });

    const convInput = el.shadowRoot?.querySelector(
      '[data-chat-preset-field="conversation_id"] sl-input'
    ) as HTMLInputElement | null;
    expect(convInput).not.toBeNull();
    convInput!.value = '  11111111-1111-1111-1111-111111111111  ';
    convInput!.dispatchEvent(new Event('sl-input', { bubbles: true }));

    const patternInput = el.shadowRoot?.querySelector(
      '[data-chat-preset-field="pattern"] sl-input'
    ) as HTMLInputElement | null;
    expect(patternInput).not.toBeNull();
    patternInput!.value = '  deploy prod  ';
    patternInput!.dispatchEvent(new Event('sl-input', { bubbles: true }));

    await vi.waitFor(() => {
      expect(compileBodies.length).toBeGreaterThan(0);
    });

    const lastBody = compileBodies[compileBodies.length - 1];
    expect(lastBody.fields.pattern).toBe('  deploy prod  ');
    expect(lastBody.fields.conversation_id).toBe('11111111-1111-1111-1111-111111111111');
  });
});
