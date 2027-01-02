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
 * Integration tests for labeled Markdown links to `scion://artifact/...`
 * references on <scion-chat-message> using the real shared markdown renderer
 * (marked + DOMPurify) (ptone/scion#13515).
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { getMarkdownRenderer } from '../../../utils/markdown.js';

vi.mock('../code-editor.js', () => ({
  getLanguageFromPath: () => 'plaintext',
}));

const apiFetchMock = vi.fn();
vi.mock('../../../client/api.js', () => ({
  apiFetch: (path: string, options?: RequestInit) => apiFetchMock(path, options),
  extractApiError: () => Promise.resolve('error'),
}));

await import('./chat-message.js');
type ScionChatMessage = import('./chat-message.js').ScionChatMessage;

const ART_ID = '00000000-0000-4000-8000-000000000000';
const ART_ID_UPPER = '5F1C2D3E-0000-4000-8000-0000000000AA';

async function mount(body: string): Promise<ScionChatMessage> {
  const el = document.createElement('scion-chat-message') as ScionChatMessage;
  el.body = body;
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot?.querySelector('.md-content')).not.toBeNull();
  });
  return el;
}

function previewTarget(el: ScionChatMessage): unknown {
  const preview = el.shadowRoot?.querySelector('scion-chat-file-preview') as
    | (HTMLElement & { target: unknown })
    | null;
  return preview?.target ?? null;
}

describe('scion-chat-message labeled scion://artifact Markdown links', () => {
  beforeEach(async () => {
    document.body.innerHTML = '';
    apiFetchMock.mockReset();
    apiFetchMock.mockImplementation(() => new Promise(() => {}));
    await getMarkdownRenderer();
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('activates a bold labeled versioned artifact link and pins the requested version', async () => {
    const el = await mount(`**[Review the guide](scion://artifact/${ART_ID}@2)**`);
    const link = el.shadowRoot?.querySelector<HTMLAnchorElement>(
      '.md-content strong a.artifact-link'
    );
    expect(link).not.toBeNull();
    expect(link?.textContent).toBe('Review the guide');
    expect(link?.getAttribute('href')).toBe('#');
    expect(link?.hasAttribute('target')).toBe(false);
    expect(link?.hasAttribute('rel')).toBe(false);
    expect(link?.dataset.artifactId).toBe(ART_ID);
    expect(link?.dataset.artifactSeq).toBe('2');

    link?.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(previewTarget(el)).toEqual({
      kind: 'artifact',
      id: ART_ID,
      seq: 2,
      name: 'Artifact',
    });
  });

  it('activates a plain labeled unversioned artifact link and normalizes uppercase UUIDs', async () => {
    const el = await mount(`[Current notes](scion://artifact/${ART_ID_UPPER})`);
    const link = el.shadowRoot?.querySelector<HTMLAnchorElement>('.md-content a.artifact-link');
    expect(link).not.toBeNull();
    expect(link?.textContent).toBe('Current notes');
    expect(link?.getAttribute('href')).toBe('#');
    expect(link?.dataset.artifactId).toBe(ART_ID_UPPER.toLowerCase());
    expect(link?.dataset.artifactSeq).toBeUndefined();

    link?.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(previewTarget(el)).toEqual({
      kind: 'artifact',
      id: ART_ID_UPPER.toLowerCase(),
      seq: 0,
      name: 'Artifact',
    });
  });

  it('preserves ordinary HTTPS links alongside labeled artifact links', async () => {
    const el = await mount(
      `[Guide](scion://artifact/${ART_ID}@2) and [Docs](https://example.com/docs)`
    );
    const links = Array.from(
      el.shadowRoot?.querySelectorAll<HTMLAnchorElement>('.md-content a') ?? []
    );
    expect(links).toHaveLength(2);
    expect(links[0].classList.contains('artifact-link')).toBe(true);
    expect(links[0].getAttribute('href')).toBe('#');
    expect(links[1].classList.contains('artifact-link')).toBe(false);
    expect(links[1].getAttribute('href')).toBe('https://example.com/docs');
    expect(links[1].getAttribute('target')).toBe('_blank');
    expect(links[1].getAttribute('rel')).toBe('noopener noreferrer');
  });

  it('keeps middle-click from opening a tab on labeled artifact links', async () => {
    const el = await mount(`[Guide](scion://artifact/${ART_ID}@2)`);
    const link = el.shadowRoot?.querySelector<HTMLAnchorElement>('a.artifact-link');
    const aux = new MouseEvent('auxclick', {
      bubbles: true,
      composed: true,
      cancelable: true,
      button: 1,
    });
    link?.dispatchEvent(aux);
    expect(aux.defaultPrevented).toBe(true);
    expect(previewTarget(el)).toBeNull();
  });

  it('does not turn @version inside a labeled artifact link text into a mention', async () => {
    const el = await mount(`[scion://artifact/${ART_ID}@2](scion://artifact/${ART_ID}@2)`);
    const link = el.shadowRoot?.querySelector<HTMLAnchorElement>('.md-content a.artifact-link');
    expect(link).not.toBeNull();
    expect(link?.querySelector('.mention')).toBeNull();
  });

  it('strips unsafe schemes, other scion:// paths, malformed refs, and case/whitespace/encoding tricks', async () => {
    const strippedLinks = [
      `[Attachment](scion://attachment/${ART_ID})`,
      `[Other](scion://other/${ART_ID})`,
      `[BadUuid](scion://artifact/not-a-uuid)`,
      `[ZeroSeq](scion://artifact/${ART_ID}@0)`,
      `[LeadingZero](scion://artifact/${ART_ID}@01)`,
      `[Query](scion://artifact/${ART_ID}?x=1)`,
      `[UpperScheme](SCION://artifact/${ART_ID})`,
      `[UpperHost](scion://ARTIFACT/${ART_ID})`,
      `[Encoded](scion://artifact/${ART_ID}%402)`,
      `[TrailingSpace](<scion://artifact/${ART_ID} >)`,
      `[JS](javascript:alert(1))`,
      `[Data](data:text/html,<script>alert(1)</script>)`,
      `[VBS](vbscript:msgbox(1))`,
    ];

    const el = await mount(strippedLinks.join(' '));
    expect(el.shadowRoot?.querySelectorAll('.md-content a.artifact-link')).toHaveLength(0);
    for (const a of Array.from(el.shadowRoot?.querySelectorAll('.md-content a') ?? [])) {
      expect(a.hasAttribute('href'), `href should be stripped for ${a.textContent}`).toBe(false);
      expect(a.hasAttribute('data-artifact-id')).toBe(false);
    }

    // Relative-encoded variants (where marked encodes leading space or colon so
    // the result is not a scion: URI) must never be promoted to artifact links.
    const relativeEncoded = await mount(
      `[Padded](<  scion://artifact/${ART_ID}  >) [EncodedScheme](scion%3A//artifact/${ART_ID})`
    );
    expect(
      relativeEncoded.shadowRoot?.querySelectorAll('.md-content a.artifact-link')
    ).toHaveLength(0);
    for (const a of Array.from(
      relativeEncoded.shadowRoot?.querySelectorAll('.md-content a') ?? []
    )) {
      expect(a.hasAttribute('data-artifact-id')).toBe(false);
    }
  });
});
