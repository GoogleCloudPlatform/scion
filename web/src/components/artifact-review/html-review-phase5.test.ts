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
import type { ScionReviewSubmitDialog } from '../shared/artifact-review-submit-dialog.js';
import type { ScionHtmlReviewPanel } from './html-review-panel.js';
import type { HTMLPendingItem } from '../../client/artifacts-html.js';
import '../shared/artifact-review-submit-dialog.js';
import './html-review-panel.js';

describe('HTML review Phase 5 — surrogate-pair initials, greedy mention batching, retry affordance & a11y', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  it('computes surrogate-pair-safe initials without splitting astral-plane code points', () => {
    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    const initialsFor = (
      panel as unknown as { initialsFor: (name: string) => string }
    ).initialsFor.bind(panel);

    expect(initialsFor('Ada Lovelace')).toBe('AL');
    expect(initialsFor('🚀Rocket')).toBe('🚀R');
    expect(initialsFor('🚀 Alice 🦊Bob')).toBe('🚀🦊');
    expect(initialsFor('   ')).toBe('?');
  });

  it('offers a Retry check button when /mentions/check fails transiently and enables Submit on recovery', async () => {
    const dlg = document.createElement('scion-review-submit-dialog') as ScionReviewSubmitDialog;
    document.body.appendChild(dlg);
    await dlg.updateComplete;

    let retryCalls = 0;
    const previewPromise = dlg.askHTMLPreview({
      viewedSeq: 1,
      ownerLabel: 'Owner Bot',
      items: [
        {
          id: 'item-1',
          targetLabel: 'Pricing card',
          body: '@Bo check this',
          isReply: false,
        },
      ],
      mentionCheck: null,
      mentionCheckError: 'Temporary network error',
      onRetryMentionCheck: () => {
        retryCalls++;
        return Promise.resolve({
          mentionCheck: {
            recipients: [
              {
                kind: 'user',
                ref: 'user-bo',
                displayName: 'Bo Reviewer',
                status: 'will_notify',
                canRead: true,
                canGrant: false,
                accountStatus: 'active',
              },
            ],
            unresolved: [],
            canGrant: false,
            truncated: false,
          },
        });
      },
    });
    await dlg.updateComplete;

    // Submit is disabled while mentionCheckError is present.
    const submitBtn = dlg.shadowRoot!.querySelector(
      'sl-button[variant="primary"]'
    ) as HTMLElement & {
      disabled?: boolean;
    };
    expect(submitBtn.hasAttribute('disabled') || submitBtn.disabled).toBe(true);

    const retryBtn = dlg.shadowRoot!.querySelector('[data-html-mentions-retry]') as HTMLElement;
    expect(retryBtn).not.toBeNull();
    retryBtn.click();

    await vi.waitFor(() => {
      expect(retryCalls).toBe(1);
      expect(dlg.shadowRoot!.querySelector('[data-html-mentions-error]')).toBeNull();
    });
    await dlg.updateComplete;

    // Submit is now enabled and clicking it confirms the preview.
    expect(submitBtn.hasAttribute('disabled')).toBe(false);
    submitBtn.click();
    await expect(previewPromise).resolves.toBe(true);
  });

  it('greedily caps submit batch at 10 distinct mentioned recipients and leaves extra items pending', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/mentions/check')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              recipients: Array.from({ length: 6 }, (_, i) => ({
                kind: 'user',
                ref: `u-${i}`,
                displayName: `User ${i}`,
                status: 'will_notify',
                canRead: true,
                canGrant: false,
                accountStatus: 'active',
              })),
              unresolved: [],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/pending')) {
        return Promise.resolve(
          new Response(JSON.stringify({ artifactId: 'art-batch', currentSeq: 1, items: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/presence')) {
        return Promise.resolve(
          new Response(JSON.stringify({ artifactId: 'art-batch', participants: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(
          JSON.stringify({
            artifactId: 'art-batch',
            revision: 1,
            currentSeq: 1,
            viewedSeq: 1,
            allowedActions: { canComment: true, canSubmit: true, canClose: true },
            targets: [],
            threads: [],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.artifactId = 'art-batch';
    panel.viewedSeq = 1;
    document.body.appendChild(panel);
    await panel.updateComplete;

    const makeItem = (id: string, refs: string[]): HTMLPendingItem => ({
      id,
      artifactId: 'art-batch',
      startedSeq: 1,
      initialAnchor: { kind: 'element', file: 'index.html', tag: 'hero' },
      viewedSeq: 1,
      rev: 1,
      anchor: { kind: 'element', file: 'index.html', tag: 'hero' },
      body: refs.map((r) => `@${r}`).join(' '),
      mentions: refs.map((ref, idx) => ({
        kind: 'user',
        ref,
        start: idx * 4,
        end: idx * 4 + 3,
      })),
      createdAt: '2026-12-17T00:00:00Z',
      updatedAt: '2026-12-17T00:00:00Z',
      expiresAt: '2027-01-16T00:00:00Z',
    });

    // Item 1 has 6 distinct mentions; Item 2 has 6 more (total 12 > 10).
    // Greedy batching should include only Item 1 in this submit preview.
    const internal = panel as unknown as {
      discussion: unknown;
      pendingItems: HTMLPendingItem[];
      pendingCurrentSeq: number;
      submitDialog: ScionReviewSubmitDialog;
      submitPending: () => Promise<boolean>;
    };
    internal.discussion = {
      artifactId: 'art-batch',
      revision: 1,
      currentSeq: 1,
      viewedSeq: 1,
      allowedActions: { canComment: true, canSubmit: true, canClose: true },
      targets: [],
      threads: [],
    };
    internal.pendingCurrentSeq = 1;
    internal.pendingItems = [
      makeItem('p1', ['u-0', 'u-1', 'u-2', 'u-3', 'u-4', 'u-5']),
      makeItem('p2', ['u-6', 'u-7', 'u-8', 'u-9', 'u-10', 'u-11']),
    ];

    let capturedPreview: { items: unknown[]; totalPendingCount?: number | undefined } | null = null;
    vi.spyOn(internal.submitDialog, 'askHTMLPreview').mockImplementation((opts) => {
      capturedPreview = { items: opts.items, totalPendingCount: opts.totalPendingCount };
      return Promise.resolve(false); // cancel after inspecting preview
    });

    const result = await internal.submitPending();
    expect(result).toBe(false);
    expect(capturedPreview).not.toBeNull();
    expect(capturedPreview!.items).toHaveLength(1);
    expect(capturedPreview!.totalPendingCount).toBe(2);
    expect(fetchMock).toHaveBeenCalled();
  });

  it('exposes accessible ARIA controls, live status region, and theme switcher', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/pending')) {
        return Promise.resolve(
          new Response(JSON.stringify({ artifactId: 'art-a11y', currentSeq: 1, items: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/presence')) {
        return Promise.resolve(
          new Response(JSON.stringify({ artifactId: 'art-a11y', participants: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(
          JSON.stringify({
            artifactId: 'art-a11y',
            revision: 1,
            currentSeq: 1,
            viewedSeq: 1,
            allowedActions: { canComment: true, canSubmit: true, canClose: true },
            targets: [],
            threads: [],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.artifactId = 'art-a11y';
    panel.viewedSeq = 1;
    panel.themeChoice = 'system';
    document.body.appendChild(panel);
    await panel.updateComplete;

    // Live region for screen readers is present.
    const live = panel.shadowRoot!.querySelector('.sr-only[aria-live="polite"]');
    expect(live).not.toBeNull();

    // Theme group buttons expose aria-pressed and emit html-review-theme.
    const themeEvents: string[] = [];
    panel.addEventListener('html-review-theme', (e) => {
      themeEvents.push((e as CustomEvent<{ theme: string }>).detail.theme);
    });
    const themeBtns = Array.from(panel.shadowRoot!.querySelectorAll('.theme-btn'));
    expect(themeBtns.length).toBe(3);
    const systemBtn = themeBtns.find((b) => b.textContent?.trim() === 'System');
    const darkBtn = themeBtns.find((b) => b.textContent?.trim() === 'Dark') as HTMLButtonElement;
    expect(systemBtn?.getAttribute('aria-pressed')).toBe('true');
    expect(darkBtn?.getAttribute('aria-pressed')).toBe('false');

    darkBtn.click();
    expect(themeEvents).toEqual(['dark']);
  });
});
