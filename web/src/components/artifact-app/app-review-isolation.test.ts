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

import { describe, it, expect, vi, afterEach } from 'vitest';
import { computeHTMLOverlay } from '../artifact-review/html-review-overlay.js';
import '../artifact-review/html-review-panel.js';
import type { ScionHtmlReviewPanel } from '../artifact-review/html-review-panel.js';

function reqUrl(input: RequestInfo | URL): string {
  if (typeof input === 'string') return input;
  if (input instanceof URL) return input.toString();
  return input.url;
}

function makeJsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('Review Isolation on Interactive App Versions', () => {
  const origFetch = globalThis.fetch;

  afterEach(() => {
    globalThis.fetch = origFetch;
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  it('computeHTMLOverlay renders only verified public target labels and file names on app versions', () => {
    const model = computeHTMLOverlay({
      layout: {
        file: 'index.html',
        tags: [{ tag: 'variance-q4', rect: { x: 10, y: 20, width: 120, height: 32 } }],
        blocks: [
          {
            elementPath: [0, 1],
            rect: { x: 10, y: 60, width: 200, height: 24 },
            text: 'Private agent output text',
          },
        ],
        ambiguousTags: [],
      },
      currentFile: 'index.html',
      viewedSeq: 1,
      validTargets: [{ tag: 'variance-q4', file: 'index.html', label: 'Explain variance' }],
      openThreads: [
        {
          id: 't-tag',
          originalSeq: 1,
          anchor: {
            kind: 'element',
            file: 'index.html',
            tag: 'variance-q4',
            label: 'SPOOFED LIVE DOM EXCERPT',
            excerpt: 'PRIVATE ANSWER LEAK',
          },
          state: 'open',
          attachment: 'attached',
          rev: 1,
          lastActivityAt: new Date().toISOString(),
          replyCount: 0,
          root: {
            id: 'c1',
            threadId: 't-tag',
            ordinal: 1,
            startedSeq: 1,
            viewedSeq: 1,
            authorKind: 'user',
            authorRef: 'bo',
            authorDisplayName: 'Bo',
            body: 'Include the units.',
            mentions: [],
            composedAt: new Date().toISOString(),
            postedAt: new Date().toISOString(),
          },
        },
        {
          id: 't-untagged',
          originalSeq: 1,
          anchor: {
            kind: 'element',
            file: 'index.html',
            elementPath: [0, 1],
            label: 'PRIVATE INPUT VALUE',
            excerpt: 'SECRET EXCERPT',
          },
          state: 'open',
          attachment: 'attached',
          rev: 1,
          lastActivityAt: new Date().toISOString(),
          replyCount: 0,
          root: {
            id: 'c2',
            threadId: 't-untagged',
            ordinal: 1,
            startedSeq: 1,
            viewedSeq: 1,
            authorKind: 'user',
            authorRef: 'bo',
            authorDisplayName: 'Bo',
            body: 'Check layout.',
            mentions: [],
            composedAt: new Date().toISOString(),
            postedAt: new Date().toISOString(),
          },
        },
      ],
      pendingItems: [],
      frameWidth: 800,
      frameHeight: 600,
      selectedThreadId: null,
      selectedPendingId: null,
      hoveredThreadId: null,
      hoveredPendingId: null,
      showFeedback: true,
      appVersion: true,
    });

    const labels = model.bubbles.map((b) => b.targetLabel);
    expect(labels).toContain('Explain variance');
    expect(labels).toContain('index.html');
    const serialized = JSON.stringify(model);
    expect(serialized).not.toContain('SPOOFED LIVE DOM EXCERPT');
    expect(serialized).not.toContain('PRIVATE ANSWER LEAK');
    expect(serialized).not.toContain('PRIVATE INPUT VALUE');
    expect(serialized).not.toContain('SECRET EXCERPT');
  });

  it('requires explicit affirmative disclosure consent before saving a text quote on app versions and falls back to public anchor when declined', async () => {
    const savedPayloads: Array<Record<string, unknown>> = [];
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = reqUrl(input);
      if (url.includes('/html-discussion/pending') && init?.method === 'POST') {
        savedPayloads.push(
          JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<string, unknown>
        );
        return Promise.resolve(makeJsonResponse({ id: 'p-1' }, 201));
      }
      if (url.includes('/html-discussion/pending')) {
        return Promise.resolve(makeJsonResponse({ items: [], currentSeq: 1 }));
      }
      if (url.includes('/html-discussion/presence')) {
        return Promise.resolve(makeJsonResponse({ artifactId: 'art-1', participants: [] }));
      }
      if (url.includes('/html-discussion')) {
        return Promise.resolve(
          makeJsonResponse({
            artifactId: 'art-1',
            revision: 1,
            currentSeq: 1,
            viewedSeq: 1,
            targets: [{ tag: 'variance-q4', file: 'index.html', label: 'Explain variance' }],
            threads: [],
            allowedActions: { canComment: true, canSubmit: true, canClose: false },
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 200));
    }) as unknown as typeof fetch;

    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 1;
    panel.entryPath = 'index.html';
    panel.appVersion = true;
    document.body.appendChild(panel);
    await new Promise((r) => setTimeout(r, 30));
    await panel.updateComplete;

    // Trigger text selection on an app version
    await panel.handleTextSelectionAction({
      file: 'index.html',
      elementPath: [0, 1],
      quote: 'Private explanation: 20 seats from enterprise expansion',
      prefix: '',
      suffix: '',
      startOffset: 0,
      endOffset: 55,
      nearestTag: 'variance-q4',
      rects: [{ x: 10, y: 10, width: 100, height: 18 }],
    });
    await panel.updateComplete;

    // Must NOT save anything before explicit consent; must show exact disclosure outside frame
    expect(savedPayloads).toHaveLength(0);
    const preview = panel.shadowRoot?.querySelector('[data-quote-disclosure-preview]');
    expect(preview?.textContent?.trim()).toBe(
      'Private explanation: 20 seats from enterprise expansion'
    );

    const noteDialog = panel.shadowRoot?.querySelector('scion-review-note-dialog') as
      | (HTMLElement & {
          askHTML: () => Promise<{ body: string; mentions?: unknown[] } | null>;
        })
      | null;
    expect(noteDialog).not.toBeNull();
    noteDialog!.askHTML = vi.fn().mockResolvedValue({ body: 'Public anchor note' });

    const buttons = Array.from(panel.shadowRoot?.querySelectorAll('.card.choice sl-button') ?? []);
    const declineBtn = buttons.find((b) => b.textContent?.includes('Decline quote'));
    expect(declineBtn).toBeDefined();

    // Clicking Decline chooses public tag anchor ONLY (no quote, no excerpt, no quoteConsent)
    (declineBtn as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));
    await panel.updateComplete;

    // After declining, disclosure preview is gone and no private quote text remains in composer
    expect(panel.shadowRoot?.querySelector('[data-quote-disclosure-preview]')).toBeNull();
    expect(panel.shadowRoot?.textContent).not.toContain(
      'Private explanation: 20 seats from enterprise expansion'
    );
    expect(savedPayloads).toHaveLength(1);
    const declinedAnchor = savedPayloads[0]?.anchor as Record<string, unknown>;
    expect(declinedAnchor.kind).toBe('element');
    expect(declinedAnchor.tag).toBe('variance-q4');
    expect(declinedAnchor.quote).toBeUndefined();
    expect(declinedAnchor.excerpt).toBeUndefined();
    expect(declinedAnchor.quoteConsent).toBeUndefined();

    // Trigger text selection again and explicitly approve quote disclosure
    noteDialog!.askHTML = vi.fn().mockResolvedValue({ body: 'Approved quote note' });
    await panel.handleTextSelectionAction({
      file: 'index.html',
      elementPath: [0, 1],
      quote: 'Private explanation: 20 seats from enterprise expansion',
      prefix: '',
      suffix: '',
      startOffset: 0,
      endOffset: 55,
      nearestTag: 'variance-q4',
      rects: [{ x: 10, y: 10, width: 100, height: 18 }],
    });
    await panel.updateComplete;

    const approveButtons = Array.from(
      panel.shadowRoot?.querySelectorAll('.card.choice sl-button') ?? []
    );
    const approveBtn = approveButtons.find((b) => b.textContent?.includes('Include quote'));
    expect(approveBtn).toBeDefined();
    (approveBtn as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));
    await panel.updateComplete;

    expect(savedPayloads).toHaveLength(2);
    const approvedAnchor = savedPayloads[1]?.anchor as Record<string, unknown>;
    expect(approvedAnchor.kind).toBe('text');
    expect(approvedAnchor.quote).toBe('Private explanation: 20 seats from enterprise expansion');
    expect(approvedAnchor.quoteConsent).toBe(true);
  });
});
