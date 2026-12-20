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
 * Integration tests for per-call `breaks` rendering across <scion-chat-message>
 * and <scion-markdown-preview> using the real shared markdown renderer.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { getMarkdownRenderer } from '../../../utils/markdown.js';
import './chat-message.js';
import '../markdown-preview.js';
import type { ScionChatMessage } from './chat-message.js';
import type { ScionMarkdownPreview } from '../markdown-preview.js';

const BULLET_WITH_LABEL = '- Status: done\n**Next:** open PR';

async function mountMessage(body: string, senderIsAgent: boolean): Promise<ScionChatMessage> {
  const el = document.createElement('scion-chat-message') as ScionChatMessage;
  el.body = body;
  el.senderIsAgent = senderIsAgent;
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot?.querySelector('.md-content')).not.toBeNull();
  });
  return el;
}

async function mountPreview(content: string): Promise<ScionMarkdownPreview> {
  const el = document.createElement('scion-markdown-preview') as ScionMarkdownPreview;
  el.content = content;
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot?.querySelector('.preview-container')).not.toBeNull();
  });
  return el;
}

describe('chat message and markdown preview breaks rendering', () => {
  beforeEach(async () => {
    document.body.innerHTML = '';
    // Pre-warm the real shared renderer so dynamic imports settle cleanly.
    await getMarkdownRenderer();
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('keeps the line break in an agent message with a bold label line under a bullet', async () => {
    const el = await mountMessage(BULLET_WITH_LABEL, true);
    const li = el.shadowRoot?.querySelector('.md-content li');
    expect(li).not.toBeNull();
    expect(li?.querySelector('br')).not.toBeNull();
    expect(li?.querySelector('strong')?.textContent).toBe('Next:');
  });

  it('leaves a user message with the same text unchanged (no <br>)', async () => {
    const el = await mountMessage(BULLET_WITH_LABEL, false);
    const li = el.shadowRoot?.querySelector('.md-content li');
    expect(li).not.toBeNull();
    expect(li?.querySelector('br')).toBeNull();
    expect(li?.querySelector('strong')?.textContent).toBe('Next:');
  });

  it('keeps fenced code blocks and block quotes intact in agent messages', async () => {
    const body = [
      '```',
      'const a = 1;',
      'const b = 2;',
      '```',
      '',
      '> quote line 1',
      '> quote line 2',
    ].join('\n');
    const el = await mountMessage(body, true);

    const code = el.shadowRoot?.querySelector('.md-content pre code');
    expect(code).not.toBeNull();
    expect(code?.querySelector('br')).toBeNull();
    expect(code?.textContent).toBe('const a = 1;\nconst b = 2;\n');

    const blockquote = el.shadowRoot?.querySelector('.md-content blockquote');
    expect(blockquote).not.toBeNull();
    expect(blockquote?.querySelector('p')).not.toBeNull();
    expect(blockquote?.textContent).toContain('quote line 1');
    expect(blockquote?.textContent).toContain('quote line 2');
  });

  it('leaves a Markdown file preview unchanged (no <br>)', async () => {
    const preview = await mountPreview(BULLET_WITH_LABEL);
    const li = preview.shadowRoot?.querySelector('.preview-container li');
    expect(li).not.toBeNull();
    expect(li?.querySelector('br')).toBeNull();
    expect(li?.querySelector('strong')?.textContent).toBe('Next:');
  });

  it('does not leak breaks: true from an agent message into a subsequent Markdown file preview', async () => {
    const agentMsg = await mountMessage(BULLET_WITH_LABEL, true);
    expect(agentMsg.shadowRoot?.querySelector('.md-content li br')).not.toBeNull();

    const preview = await mountPreview(BULLET_WITH_LABEL);
    const li = preview.shadowRoot?.querySelector('.preview-container li');
    expect(li).not.toBeNull();
    expect(li?.querySelector('br')).toBeNull();
  });

  it('still escapes and sanitizes raw HTML in agent messages with breaks enabled', async () => {
    const body =
      'Use <template> and <script>alert(1)</script>\n<img src="x" onerror="alert(1)">\n[click](javascript:alert(1))';
    const el = await mountMessage(body, true);
    const content = el.shadowRoot?.querySelector('.md-content');
    expect(content).not.toBeNull();
    expect(content?.querySelector('script')).toBeNull();
    expect(content?.querySelector('template')).toBeNull();
    expect(content?.querySelector('img')).toBeNull();
    expect(content?.querySelector('[onerror]')).toBeNull();
    expect(content?.querySelector('a')?.getAttribute('href')).toBeNull();
    expect(content?.querySelector('br')).not.toBeNull();
    expect(content?.textContent).toContain('<template>');
    expect(content?.textContent).toContain('<script>alert(1)</script>');
  });
});
