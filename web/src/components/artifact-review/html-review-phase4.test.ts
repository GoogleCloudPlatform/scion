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
import {
  generateHTMLPresenceTabID,
  scalarToUtf16Offset,
  utf16ToScalarOffset,
} from '../../client/artifacts-html.js';
import type { ScionReviewNoteDialog } from './review-note-dialog.js';
import type { ScionReviewSubmitDialog } from '../shared/artifact-review-submit-dialog.js';
import type { ScionHtmlReviewPanel } from './html-review-panel.js';
import './review-note-dialog.js';
import '../shared/artifact-review-submit-dialog.js';
import './html-review-panel.js';

describe('HTML review Phase 4 — Unicode offsets & presence tab IDs', () => {
  it('converts UTF-16 and Unicode scalar offsets accurately across surrogate pairs', () => {
    const text = '🎉 @bo';
    // '🎉' is 2 UTF-16 code units, 1 Unicode scalar.
    expect(utf16ToScalarOffset(text, 3)).toBe(2); // '@'
    expect(utf16ToScalarOffset(text, 6)).toBe(5); // end of '@bo'
    expect(scalarToUtf16Offset(text, 2)).toBe(3);
    expect(scalarToUtf16Offset(text, 5)).toBe(6);
  });

  it('generates 128-bit base64url tab IDs matching sessionIDPattern', () => {
    const id1 = generateHTMLPresenceTabID();
    const id2 = generateHTMLPresenceTabID();
    expect(id1).toMatch(/^[A-Za-z0-9_-]{22,64}$/);
    expect(id2).toMatch(/^[A-Za-z0-9_-]{22,64}$/);
    expect(id1).not.toBe(id2);
  });
});

describe('HTML review Phase 4 — typed mention chips in review-note-dialog', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('tracks typed mention chips with scalar offsets and drops binding on chip edit', async () => {
    const dlg = document.createElement('scion-review-note-dialog') as ScionReviewNoteDialog;
    dlg.mentionsEnabled = true;
    document.body.appendChild(dlg);
    await dlg.updateComplete;

    const promise = dlg.askHTML({ title: 'Add comment', note: '' });
    await dlg.updateComplete;

    const ta = dlg.shadowRoot!.querySelector('textarea')!;
    // Type emoji + "@b"
    ta.value = '🎉 @b';
    ta.selectionStart = 5;
    ta.selectionEnd = 5;
    ta.dispatchEvent(new Event('input'));
    await dlg.updateComplete;

    // Accept mention from autocomplete (using internal handler via custom event on autocomplete or direct dispatch)
    const accept = new CustomEvent('mention-accept', {
      detail: { slug: 'bo', triggerStart: 3, principal: { kind: 'user', ref: 'user-bo-1' } },
      bubbles: true,
      composed: true,
    });
    // Trigger onMentionAccept via the private handler bound on scion-mention-autocomplete
    (dlg as unknown as { onMentionAccept: (e: CustomEvent) => void }).onMentionAccept(accept);
    await dlg.updateComplete;

    expect(ta.value).toBe('🎉 @bo ');
    expect(dlg.shadowRoot!.querySelector('[data-mention-ref="user:user-bo-1"]')).not.toBeNull();

    // Pressing Enter submits with exact Unicode scalar offsets [2, 5) for "@bo".
    ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    const res = await promise;
    expect(res).not.toBeNull();
    expect(res!.body).toBe('🎉 @bo');
    expect(res!.mentions).toEqual([{ kind: 'user', ref: 'user-bo-1', start: 2, end: 5 }]);

    // Now test editing inside a chip removes its binding.
    const promise2 = dlg.askHTML({
      title: 'Edit comment',
      note: 'Hi @bo there',
      mentions: [{ kind: 'user', ref: 'user-bo-1', start: 3, end: 6 }],
    });
    await dlg.updateComplete;
    const ta2 = dlg.shadowRoot!.querySelector('textarea')!;
    ta2.value = 'Hi @bX there';
    ta2.dispatchEvent(new Event('input'));
    await dlg.updateComplete;

    expect(dlg.shadowRoot!.querySelector('[data-mention-ref="user:user-bo-1"]')).toBeNull();
    ta2.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    const res2 = await promise2;
    expect(res2!.mentions).toEqual([]);
  });
});

describe('HTML review Phase 4 — submit preview repair gating & no grant escalation', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('requires repair on no_access/unresolved/truncated and hides canGrant controls', async () => {
    const dlg = document.createElement('scion-review-submit-dialog') as ScionReviewSubmitDialog;
    document.body.appendChild(dlg);
    await dlg.updateComplete;

    const p = dlg.askHTMLPreview({
      viewedSeq: 1,
      ownerLabel: 'Owner Bot',
      items: [{ id: 'p1', targetLabel: 'Card', body: 'Check @bo', isReply: false }],
      mentionCheck: {
        canGrant: true, // Server or test might say true; HTML mode MUST hide grant escalation
        recipients: [
          {
            kind: 'user',
            ref: 'user-bo',
            displayName: 'Bo',
            status: 'no_access',
            canRead: false,
            canGrant: true,
          },
        ],
        unresolved: ['user:missing'],
        truncated: false,
      },
    });
    await dlg.updateComplete;

    const submitBtn = dlg.shadowRoot!.querySelector(
      'sl-button[variant="primary"]'
    ) as HTMLElement & { disabled?: boolean };
    expect(submitBtn.hasAttribute('disabled') || submitBtn.disabled).toBe(true);
    expect(dlg.shadowRoot!.querySelector('[data-html-mentions-blocked]')).not.toBeNull();
    expect(dlg.shadowRoot!.querySelector('[data-html-mentions-unresolved]')).not.toBeNull();
    // Grant checkboxes and opt-out checkbox must NOT render in HTML mode.
    expect(dlg.shadowRoot!.querySelector('sl-checkbox')).toBeNull();

    // Cancel resolves false.
    const cancelBtn = dlg.shadowRoot!.querySelector('sl-button[variant="default"]') as HTMLElement;
    cancelBtn.click();
    expect(await p).toBe(false);
  });
});

describe('HTML review Phase 4 — presence roster & server-resolved mention display names', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders presence disclosure, grouped initials with overflow, and server-resolved mention chips', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const method = init?.method ?? 'GET';
      if (url.includes('/html-discussion/presence/') && method === 'PUT') {
        return Promise.resolve(
          new Response(
            JSON.stringify({ viewedSeq: 1, expiresAt: '2026-12-17T12:00:45Z', ttlSeconds: 45 }),
            {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            }
          )
        );
      }
      if (url.includes('/html-discussion/presence/') && method === 'DELETE') {
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (url.endsWith('/html-discussion/presence')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              artifactId: 'art-1',
              participants: [
                { displayName: 'Ada Lovelace', versions: [1] },
                { displayName: 'Bo Reviewer', versions: [1] },
                { displayName: 'Cara Designer', versions: [1, 2] },
                { displayName: 'Dan Lead', versions: [2] },
                { displayName: 'Eve Extra', versions: [2] },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/html-discussion/pending')) {
        return Promise.resolve(
          new Response(JSON.stringify({ artifactId: 'art-1', currentSeq: 1, items: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(
          JSON.stringify({
            artifactId: 'art-1',
            revision: 1,
            currentSeq: 1,
            viewedSeq: 1,
            allowedActions: { canComment: true, canSubmit: true, canClose: false },
            targets: [{ tag: 'card', file: 'index.html', label: 'Card' }],
            threads: [
              {
                id: 't1',
                originalSeq: 1,
                anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Card' },
                followingTag: 'card',
                state: 'open',
                attachment: 'attached',
                rev: 1,
                lastActivityAt: '2026-12-17T12:00:00Z',
                replyCount: 0,
                root: {
                  id: 'c1',
                  threadId: 't1',
                  ordinal: 1,
                  startedSeq: 1,
                  viewedSeq: 1,
                  authorKind: 'user',
                  authorRef: 'u1',
                  authorDisplayName: 'Ada Lovelace',
                  body: 'Please check @bo-raw',
                  mentions: [
                    { kind: 'user', ref: 'u2', start: 13, end: 20, displayName: 'Bo Authorized' },
                  ],
                  composedAt: '2026-12-17T12:00:00Z',
                  postedAt: '2026-12-17T12:00:00Z',
                },
              },
            ],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 1;
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot!.querySelector('.presence-badge')).not.toBeNull();
      expect(panel.shadowRoot!.querySelector('.mention-chip')).not.toBeNull();
    });

    // Entry disclosure is visible.
    expect(panel.shadowRoot!.textContent).toContain(
      'Your name is visible to collaborators while Review is open.'
    );
    // 4 visible badges + "+1" overflow button.
    expect(panel.shadowRoot!.querySelectorAll('.presence-badge').length).toBe(4);
    expect(panel.shadowRoot!.querySelector('.presence-overflow-btn')?.textContent?.trim()).toBe(
      '+1'
    );
    // SEC-4: Server-resolved DisplayName rendered instead of raw body text "@bo-raw".
    const chip = panel.shadowRoot!.querySelector('.mention-chip');
    expect(chip?.textContent).toBe('@Bo Authorized');

    // Disconnecting sends best-effort DELETE presence.
    panel.remove();
    const deleteCalled = fetchMock.mock.calls.some(([input, init]) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      return url.includes('/html-discussion/presence/') && init?.method === 'DELETE';
    });
    expect(deleteCalled).toBe(true);
  });

  it('renders mentions without a server-resolved displayName as plain unbound text', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const method = init?.method ?? 'GET';
      if (url.includes('/html-discussion/presence/') && method === 'PUT') {
        return Promise.resolve(
          new Response(
            JSON.stringify({ viewedSeq: 1, expiresAt: '2026-12-17T12:00:45Z', ttlSeconds: 45 }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/html-discussion/presence/') && method === 'DELETE') {
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (url.endsWith('/html-discussion/presence')) {
        return Promise.resolve(
          new Response(JSON.stringify({ artifactId: 'art-1', participants: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/html-discussion/pending')) {
        return Promise.resolve(
          new Response(JSON.stringify({ artifactId: 'art-1', currentSeq: 1, items: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(
          JSON.stringify({
            artifactId: 'art-1',
            revision: 1,
            currentSeq: 1,
            viewedSeq: 1,
            allowedActions: { canComment: true, canSubmit: true, canClose: false },
            targets: [{ tag: 'card', file: 'index.html', label: 'Card' }],
            threads: [
              {
                id: 't1',
                originalSeq: 1,
                anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Card' },
                followingTag: 'card',
                state: 'open',
                attachment: 'attached',
                rev: 1,
                lastActivityAt: '2026-12-17T12:00:00Z',
                replyCount: 0,
                root: {
                  id: 'c1',
                  threadId: 't1',
                  ordinal: 1,
                  startedSeq: 1,
                  viewedSeq: 1,
                  authorKind: 'user',
                  authorRef: 'u1',
                  authorDisplayName: 'Ada Lovelace',
                  body: 'Check @unverified-handle please',
                  mentions: [{ kind: 'user', ref: 'u2', start: 6, end: 24, displayName: '' }],
                  composedAt: '2026-12-17T12:00:00Z',
                  postedAt: '2026-12-17T12:00:00Z',
                },
              },
            ],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 1;
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot!.querySelector('.card-body')).not.toBeNull();
    });

    const cardBody = panel.shadowRoot!.querySelector('.card-body')!;
    expect(cardBody.textContent).toContain('Check @unverified-handle please');
    expect(cardBody.querySelector('.mention-chip')).toBeNull();
  });

  it('caps submitPending to 50 items per submit and keeps the 51st pending', async () => {
    const makePendingItem = (i: number) => ({
      id: `p-${i}`,
      rev: 1,
      startedSeq: 1,
      viewedSeq: 1,
      initialAnchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Card' },
      anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Card' },
      body: `Pending note ${i}`,
      mentions: [],
      composedAt: '2026-12-17T12:00:00Z',
      updatedAt: '2026-12-17T12:00:00Z',
    });
    let serverPending = Array.from({ length: 51 }, (_, idx) => makePendingItem(idx + 1));
    let submittedPayload: { items?: Array<{ id: string; expectedRev: number }> } | null = null;

    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const method = init?.method ?? 'GET';
      if (url.includes('/html-discussion/presence/') && method === 'PUT') {
        return Promise.resolve(
          new Response(
            JSON.stringify({ viewedSeq: 1, expiresAt: '2026-12-17T12:00:45Z', ttlSeconds: 45 }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/html-discussion/presence/') && method === 'DELETE') {
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (url.endsWith('/html-discussion/presence')) {
        return Promise.resolve(
          new Response(JSON.stringify({ artifactId: 'art-1', participants: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/html-discussion/submit') && method === 'POST') {
        const rawBody = typeof init?.body === 'string' ? init.body : '{}';
        submittedPayload = JSON.parse(rawBody) as {
          items?: Array<{ id: string; expectedRev: number }>;
        };
        const submittedIds = new Set((submittedPayload.items ?? []).map((it) => it.id));
        serverPending = serverPending.filter((p) => !submittedIds.has(p.id));
        return Promise.resolve(
          new Response(JSON.stringify({ submitted: submittedIds.size }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/html-discussion/pending')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({ artifactId: 'art-1', currentSeq: 1, items: serverPending }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(
          JSON.stringify({
            artifactId: 'art-1',
            revision: 1,
            currentSeq: 1,
            viewedSeq: 1,
            allowedActions: { canComment: true, canSubmit: true, canClose: false },
            targets: [{ tag: 'card', file: 'index.html', label: 'Card' }],
            threads: [],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 1;
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot!.textContent).toContain('Pending · only you (51)');
    });

    const submitDialog = panel.shadowRoot!.querySelector(
      'scion-review-submit-dialog'
    ) as ScionReviewSubmitDialog;
    expect(submitDialog).not.toBeNull();

    const submitPromise = (
      panel as unknown as { submitPending: () => Promise<void> }
    ).submitPending();
    await vi.waitFor(() => {
      expect(
        submitDialog.shadowRoot!.querySelector('[data-html-submit-batch-note]')
      ).not.toBeNull();
    });

    // Preview shows 50 of 51 items.
    expect(submitDialog.shadowRoot!.querySelectorAll('.recipient-row').length).toBe(50);
    expect(submitDialog.shadowRoot!.textContent).toContain('50 of 51 pending items');

    // Confirm submit.
    const confirmBtn = submitDialog.shadowRoot!.querySelector(
      'sl-button[variant="primary"]'
    ) as HTMLElement;
    confirmBtn.click();
    await submitPromise;
    await panel.updateComplete;

    // Exactly 50 items sent to submitHTMLDiscussion; 51st stays pending.
    expect(submittedPayload).not.toBeNull();
    expect(submittedPayload!.items).toHaveLength(50);
    expect(submittedPayload!.items![0].id).toBe('p-1');
    expect(submittedPayload!.items![49].id).toBe('p-50');
    expect(serverPending.map((p) => p.id)).toEqual(['p-51']);
    expect(panel.shadowRoot!.textContent).toContain('Pending · only you (1)');
    expect(panel.shadowRoot!.textContent).toContain('Pending note 51');
  });
});
