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

// @vitest-environment happy-dom

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { apiFetch } from '../../../client/api.js';
import { LAST_THREAD_ERROR_MESSAGE } from '../../../client/chat-conversation-lifecycle.js';
import type { ScionChatBulkCleanupDialog } from './chat-bulk-cleanup-dialog.js';

vi.mock('../../../client/api.js', async () => {
  const actual =
    await vi.importActual<typeof import('../../../client/api.js')>('../../../client/api.js');
  return {
    ...actual,
    apiFetch: vi.fn(),
  };
});

const apiFetchMock = vi.mocked(apiFetch);

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

async function mountDialog(opts?: {
  mode?: 'direct' | 'group';
  projectId?: string;
  projectName?: string;
  pageLimit?: number;
  open?: boolean;
}): Promise<ScionChatBulkCleanupDialog> {
  const el = document.createElement('scion-chat-bulk-cleanup-dialog') as ScionChatBulkCleanupDialog;
  el.mode = opts?.mode ?? 'direct';
  el.projectId = opts?.projectId ?? '';
  el.projectName = opts?.projectName ?? '';
  if (opts?.pageLimit !== undefined) el.pageLimit = opts.pageLimit;
  el.open = opts?.open ?? true;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

describe('scion-chat-bulk-cleanup-dialog', () => {
  beforeAll(async () => {
    await import('./chat-bulk-cleanup-dialog.js');
  });

  beforeEach(() => {
    apiFetchMock.mockReset();
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('defaults to 90 days, archive action, agents-only DMs, and disabled confirm', async () => {
    const el = await mountDialog({ mode: 'direct' });
    const daysInput = el.shadowRoot!.querySelector('[data-bulk-days-input]') as HTMLInputElement;
    const actionGroup = el.shadowRoot!.querySelector(
      '[data-bulk-action-group]'
    ) as HTMLInputElement;
    const includePeople = el.shadowRoot!.querySelector(
      '[data-bulk-include-people]'
    ) as HTMLInputElement;
    const confirmBtn = el.shadowRoot!.querySelector('[data-bulk-confirm-btn]') as HTMLButtonElement;

    expect(daysInput.value).toBe('90');
    expect(actionGroup.value).toBe('archive');
    expect(includePeople).not.toBeNull();
    expect(includePeople.checked).toBe(false);
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);
  });

  it('validates inactivity days in 1..36500 and disables Preview on invalid input', async () => {
    const el = await mountDialog();
    const daysInput = el.shadowRoot!.querySelector('[data-bulk-days-input]') as HTMLInputElement;
    const previewBtn = el.shadowRoot!.querySelector('[data-bulk-preview-btn]') as HTMLButtonElement;

    daysInput.value = '0';
    daysInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-bulk-validation-error]')).not.toBeNull();
    expect(previewBtn.hasAttribute('disabled')).toBe(true);

    daysInput.value = '36501';
    daysInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-bulk-validation-error]')).not.toBeNull();
    expect(previewBtn.hasAttribute('disabled')).toBe(true);

    daysInput.value = '30';
    daysInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-bulk-validation-error]')).toBeNull();
    expect(previewBtn.hasAttribute('disabled')).toBe(false);
  });

  it('previews DMs with peerKind=agent by default and peerKind=any when Include DMs with people is checked', async () => {
    apiFetchMock.mockResolvedValueOnce(
      jsonResponse({
        dryRun: true,
        action: 'archive',
        inactiveBefore: '2026-08-31T00:00:00Z',
        items: [
          {
            conversationId: 'conv-1',
            kind: 'direct',
            key: 'dm:user:u1:agent:a1',
            peer: { kind: 'agent', id: 'a1', name: 'old-bot' },
            projectId: null,
            displayName: 'old-bot',
            lastActivityAt: '2026-07-01T12:00:00Z',
            archivedAt: null,
            status: 'would_archive',
            reason: null,
          },
        ],
        truncated: false,
      })
    );

    const el = await mountDialog({ mode: 'direct' });
    const previewBtn = el.shadowRoot!.querySelector('[data-bulk-preview-btn]') as HTMLElement;
    previewBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).not.toBeNull();
    });

    expect(apiFetchMock).toHaveBeenCalledTimes(1);
    const firstBody = JSON.parse(apiFetchMock.mock.calls[0][1]?.body as string);
    expect(firstBody).toEqual({
      action: 'archive',
      inactiveDays: 90,
      kinds: ['direct'],
      peerKind: 'agent',
      dryRun: true,
      limit: 100,
    });
    expect(el.shadowRoot!.textContent).toContain('old-bot');
    expect(el.shadowRoot!.textContent).toContain('1 to archive');

    // Checking "Include DMs with people" invalidates preview and sends peerKind=any
    const includePeople = el.shadowRoot!.querySelector(
      '[data-bulk-include-people]'
    ) as HTMLInputElement;
    includePeople.checked = true;
    includePeople.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).toBeNull();

    apiFetchMock.mockResolvedValueOnce(
      jsonResponse({
        dryRun: true,
        action: 'archive',
        inactiveBefore: '2026-08-31T00:00:00Z',
        items: [],
        truncated: false,
      })
    );
    previewBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-empty]')).not.toBeNull();
    });
    const secondBody = JSON.parse(apiFetchMock.mock.calls[1][1]?.body as string);
    expect(secondBody.peerKind).toBe('any');
    const confirmBtn = el.shadowRoot!.querySelector('[data-bulk-confirm-btn]') as HTMLButtonElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);
  });

  it('explains last_thread skips in group mode and disables Confirm when nothing is actionable', async () => {
    apiFetchMock.mockResolvedValueOnce(
      jsonResponse({
        dryRun: true,
        action: 'archive',
        inactiveBefore: '2026-08-31T00:00:00Z',
        items: [
          {
            conversationId: 'conv-t1',
            kind: 'group',
            key: 'topic-1',
            peer: null,
            projectId: 'proj-1',
            displayName: 'general',
            lastActivityAt: '2026-07-01T12:00:00Z',
            archivedAt: null,
            status: 'skipped',
            reason: 'last_thread',
          },
        ],
        truncated: false,
      })
    );

    const el = await mountDialog({ mode: 'group', projectId: 'proj-1', projectName: 'Alpha' });
    expect(el.shadowRoot!.querySelector('[data-bulk-include-people]')).toBeNull();
    expect(el.shadowRoot!.textContent).toContain('Alpha');

    const previewBtn = el.shadowRoot!.querySelector('[data-bulk-preview-btn]') as HTMLElement;
    previewBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).not.toBeNull();
    });

    const reqBody = JSON.parse(apiFetchMock.mock.calls[0][1]?.body as string);
    expect(reqBody).toEqual({
      action: 'archive',
      inactiveDays: 90,
      kinds: ['group'],
      projectId: 'proj-1',
      dryRun: true,
      limit: 100,
    });

    expect(el.shadowRoot!.querySelector('[data-bulk-reason="last_thread"]')?.textContent).toContain(
      LAST_THREAD_ERROR_MESSAGE
    );
    const confirmBtn = el.shadowRoot!.querySelector('[data-bulk-confirm-btn]') as HTMLButtonElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);
  });

  it('shows irreversible all-participants delete warning, executes with preview inactiveBefore across truncated pages, and emits lifecycle events', async () => {
    apiFetchMock
      // 1. Preview
      .mockResolvedValueOnce(
        jsonResponse({
          dryRun: true,
          action: 'delete',
          inactiveBefore: '2026-08-31T00:00:00Z',
          items: [
            {
              conversationId: 'conv-1',
              kind: 'direct',
              key: 'dm:user:u1:agent:a1',
              peer: { kind: 'agent', id: 'a1', name: 'bot-1' },
              projectId: null,
              displayName: 'bot-1',
              lastActivityAt: '2026-06-01T00:00:00Z',
              archivedAt: '2026-06-15T00:00:00Z',
              status: 'would_delete',
              reason: null,
            },
          ],
          truncated: true,
        })
      )
      // 2. Execute page 1
      .mockResolvedValueOnce(
        jsonResponse({
          dryRun: false,
          action: 'delete',
          inactiveBefore: '2026-08-31T00:00:00Z',
          items: [
            {
              conversationId: 'conv-1',
              kind: 'direct',
              key: 'dm:user:u1:agent:a1',
              peer: { kind: 'agent', id: 'a1', name: 'bot-1' },
              projectId: null,
              displayName: 'bot-1',
              lastActivityAt: '2026-06-01T00:00:00Z',
              archivedAt: '2026-06-15T00:00:00Z',
              status: 'deleted',
              reason: null,
            },
          ],
          truncated: true,
        })
      )
      // 3. Pre-page 2 dry-run peek (for exact per-key toast suppression)
      .mockResolvedValueOnce(
        jsonResponse({
          dryRun: true,
          action: 'delete',
          inactiveBefore: '2026-08-31T00:00:00Z',
          items: [
            {
              conversationId: 'conv-2',
              kind: 'direct',
              key: 'dm:user:u1:agent:a2',
              peer: { kind: 'agent', id: 'a2', name: 'bot-2' },
              projectId: null,
              displayName: 'bot-2',
              lastActivityAt: '2026-06-02T00:00:00Z',
              archivedAt: null,
              status: 'would_delete',
              reason: null,
            },
          ],
          truncated: false,
        })
      )
      // 4. Execute page 2
      .mockResolvedValueOnce(
        jsonResponse({
          dryRun: false,
          action: 'delete',
          inactiveBefore: '2026-08-31T00:00:00Z',
          items: [
            {
              conversationId: 'conv-2',
              kind: 'direct',
              key: 'dm:user:u1:agent:a2',
              peer: { kind: 'agent', id: 'a2', name: 'bot-2' },
              projectId: null,
              displayName: 'bot-2',
              lastActivityAt: '2026-06-02T00:00:00Z',
              archivedAt: null,
              status: 'deleted',
              reason: null,
            },
          ],
          truncated: false,
        })
      );

    const el = await mountDialog({ mode: 'direct', pageLimit: 1 });
    const events: string[] = [];
    el.addEventListener('bulk-cleanup-deleting', (e) =>
      events.push(`deleting:${(e as CustomEvent<{ keys: string[] }>).detail.keys.join(',')}`)
    );
    el.addEventListener('bulk-cleanup-completed', () => events.push('completed'));
    el.addEventListener('bulk-cleanup-delete-settled', (e) =>
      events.push(`settled:${(e as CustomEvent<{ keys: string[] }>).detail.keys.join(',')}`)
    );

    // Switch action to delete
    const actionGroup = el.shadowRoot!.querySelector(
      '[data-bulk-action-group]'
    ) as HTMLInputElement;
    actionGroup.value = 'delete';
    actionGroup.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;

    // Preview
    (el.shadowRoot!.querySelector('[data-bulk-preview-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-delete-warning]')).not.toBeNull();
    });
    const warningText =
      el.shadowRoot!.querySelector('[data-bulk-delete-warning]')?.textContent ?? '';
    expect(warningText).toContain('all participants');
    expect(warningText).toContain('cannot be undone');
    expect(warningText).toContain('including more not shown above');
    expect(el.shadowRoot!.querySelector('[data-bulk-truncated]')).not.toBeNull();

    // Confirm
    const confirmBtn = el.shadowRoot!.querySelector('[data-bulk-confirm-btn]') as HTMLButtonElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(false);
    confirmBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-results]')).not.toBeNull();
    });

    expect(apiFetchMock).toHaveBeenCalledTimes(4);
    const execBody1 = JSON.parse(apiFetchMock.mock.calls[1][1]?.body as string);
    const peekBody2 = JSON.parse(apiFetchMock.mock.calls[2][1]?.body as string);
    const execBody2 = JSON.parse(apiFetchMock.mock.calls[3][1]?.body as string);
    expect(execBody1).toEqual({
      action: 'delete',
      inactiveBefore: '2026-08-31T00:00:00Z',
      kinds: ['direct'],
      peerKind: 'agent',
      dryRun: false,
      limit: 1,
    });
    expect(peekBody2).toEqual({ ...execBody1, dryRun: true });
    expect(execBody2).toEqual(execBody1);

    const summaryText =
      el.shadowRoot!.querySelector('[data-bulk-results-summary]')?.textContent ?? '';
    expect(summaryText).toContain('2 deleted');
    expect(el.shadowRoot!.textContent).toContain('Completed in 2 batches');
    expect(events).toEqual([
      'deleting:dm:user:u1:agent:a1',
      'settled:dm:user:u1:agent:a1',
      'deleting:dm:user:u1:agent:a2',
      'settled:dm:user:u1:agent:a2',
      'completed',
    ]);
  });

  it('ignores bubbled sl-request-close events from nested controls', async () => {
    const el = await mountDialog();
    const closeSpy = vi.fn();
    el.addEventListener('bulk-cleanup-close', closeSpy);

    const innerInput = el.shadowRoot!.querySelector('[data-bulk-days-input]') as HTMLElement;
    innerInput.dispatchEvent(
      new CustomEvent('sl-request-close', { bubbles: true, composed: true })
    );
    expect(closeSpy).not.toHaveBeenCalled();

    const dialog = el.shadowRoot!.querySelector('sl-dialog') as HTMLElement;
    dialog.dispatchEvent(new CustomEvent('sl-request-close', { bubbles: true }));
    expect(closeSpy).toHaveBeenCalledTimes(1);
  });

  it('drops stale in-flight preview responses after close and reopen on a different project (R1)', async () => {
    let resolveProjA!: (res: Response) => void;
    apiFetchMock.mockImplementationOnce(
      () =>
        new Promise<Response>((resolve) => {
          resolveProjA = resolve;
        })
    );

    const el = await mountDialog({ mode: 'group', projectId: 'proj-A', projectName: 'Project A' });
    (el.shadowRoot!.querySelector('[data-bulk-preview-btn]') as HTMLElement).click();
    await el.updateComplete;

    // Close dialog and reopen for proj-B before proj-A's preview resolves
    el.open = false;
    await el.updateComplete;
    el.projectId = 'proj-B';
    el.projectName = 'Project B';
    el.open = true;
    await el.updateComplete;

    // Now proj-A's stale preview arrives
    resolveProjA(
      jsonResponse({
        dryRun: true,
        action: 'archive',
        inactiveBefore: '2026-08-31T00:00:00Z',
        items: [
          {
            conversationId: 'conv-a1',
            kind: 'group',
            key: 'topic-a1',
            peer: null,
            projectId: 'proj-A',
            displayName: 'stale-thread-a',
            lastActivityAt: '2026-06-01T00:00:00Z',
            archivedAt: null,
            status: 'would_archive',
            reason: null,
          },
        ],
        truncated: false,
      })
    );
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;

    // Stale preview MUST be dropped and Confirm MUST remain disabled
    expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).toBeNull();
    const confirmBtn = el.shadowRoot!.querySelector('[data-bulk-confirm-btn]') as HTMLButtonElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);
  });

  it('invalidates preview and disables Confirm when action or scope changes after preview (R1)', async () => {
    apiFetchMock.mockResolvedValueOnce(
      jsonResponse({
        dryRun: true,
        action: 'archive',
        inactiveBefore: '2026-08-31T00:00:00Z',
        items: [
          {
            conversationId: 'conv-1',
            kind: 'direct',
            key: 'dm:user:u1:agent:a1',
            peer: { kind: 'agent', id: 'a1', name: 'old-bot' },
            projectId: null,
            displayName: 'old-bot',
            lastActivityAt: '2026-06-01T00:00:00Z',
            archivedAt: null,
            status: 'would_archive',
            reason: null,
          },
        ],
        truncated: false,
      })
    );

    const el = await mountDialog({ mode: 'direct' });
    (el.shadowRoot!.querySelector('[data-bulk-preview-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).not.toBeNull();
    });
    const confirmBtn = el.shadowRoot!.querySelector('[data-bulk-confirm-btn]') as HTMLButtonElement;
    expect(confirmBtn.hasAttribute('disabled')).toBe(false);

    // Changing action invalidates preview and disables Confirm
    const actionGroup = el.shadowRoot!.querySelector(
      '[data-bulk-action-group]'
    ) as HTMLInputElement;
    actionGroup.value = 'delete';
    actionGroup.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).toBeNull();
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);

    // Re-preview, then switch mode/projectId -> resets preview and disables Confirm
    apiFetchMock.mockResolvedValueOnce(
      jsonResponse({
        dryRun: true,
        action: 'delete',
        inactiveBefore: '2026-08-31T00:00:00Z',
        items: [
          {
            conversationId: 'conv-1',
            kind: 'direct',
            key: 'dm:user:u1:agent:a1',
            peer: { kind: 'agent', id: 'a1', name: 'old-bot' },
            projectId: null,
            displayName: 'old-bot',
            lastActivityAt: '2026-06-01T00:00:00Z',
            archivedAt: null,
            status: 'would_delete',
            reason: null,
          },
        ],
        truncated: false,
      })
    );
    (el.shadowRoot!.querySelector('[data-bulk-preview-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).not.toBeNull();
    });
    el.mode = 'group';
    el.projectId = 'proj-2';
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).toBeNull();
    expect(confirmBtn.hasAttribute('disabled')).toBe(true);
  });

  it('settles active delete keys via rail hook if dialog disconnects mid-run (O1)', async () => {
    let resolveExec!: (res: Response) => void;
    apiFetchMock
      .mockResolvedValueOnce(
        jsonResponse({
          dryRun: true,
          action: 'delete',
          inactiveBefore: '2026-08-31T00:00:00Z',
          items: [
            {
              conversationId: 'conv-1',
              kind: 'direct',
              key: 'dm:user:u1:agent:a1',
              peer: { kind: 'agent', id: 'a1', name: 'old-bot' },
              projectId: null,
              displayName: 'old-bot',
              lastActivityAt: '2026-06-01T00:00:00Z',
              archivedAt: null,
              status: 'would_delete',
              reason: null,
            },
          ],
          truncated: false,
        })
      )
      .mockImplementationOnce(
        () =>
          new Promise<Response>((resolve) => {
            resolveExec = resolve;
          })
      );

    const hookCalls: Array<{ op: string; keys: string[] }> = [];
    const el = await mountDialog({ mode: 'direct' });
    el.onBulkDeleteKeys = (op, keys) => hookCalls.push({ op, keys });

    const actionGroup = el.shadowRoot!.querySelector(
      '[data-bulk-action-group]'
    ) as HTMLInputElement;
    actionGroup.value = 'delete';
    actionGroup.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;

    (el.shadowRoot!.querySelector('[data-bulk-preview-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-bulk-confirm-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(hookCalls).toEqual([{ op: 'add', keys: ['dm:user:u1:agent:a1'] }]);
    });

    // Disconnect mid-run (e.g. feature flag turned off)
    el.remove();
    expect(hookCalls).toEqual([
      { op: 'add', keys: ['dm:user:u1:agent:a1'] },
      { op: 'remove', keys: ['dm:user:u1:agent:a1'] },
    ]);

    // Resolve dangling promise cleanly
    resolveExec(
      jsonResponse({
        dryRun: false,
        action: 'delete',
        inactiveBefore: '2026-08-31T00:00:00Z',
        items: [],
        truncated: false,
      })
    );
    await new Promise((r) => setTimeout(r, 0));
  });

  it('shows persistent-error wording instead of retry-again when run stops with mutated=0 due to errors (O3)', async () => {
    apiFetchMock
      .mockResolvedValueOnce(
        jsonResponse({
          dryRun: true,
          action: 'archive',
          inactiveBefore: '2026-08-31T00:00:00Z',
          items: [
            {
              conversationId: 'conv-1',
              kind: 'direct',
              key: 'dm:user:u1:agent:a1',
              peer: { kind: 'agent', id: 'a1', name: 'old-bot' },
              projectId: null,
              displayName: 'old-bot',
              lastActivityAt: '2026-06-01T00:00:00Z',
              archivedAt: null,
              status: 'would_archive',
              reason: null,
            },
          ],
          truncated: true,
        })
      )
      .mockResolvedValueOnce(
        jsonResponse({
          dryRun: false,
          action: 'archive',
          inactiveBefore: '2026-08-31T00:00:00Z',
          items: [
            {
              conversationId: 'conv-1',
              kind: 'direct',
              key: 'dm:user:u1:agent:a1',
              peer: { kind: 'agent', id: 'a1', name: 'old-bot' },
              projectId: null,
              displayName: 'old-bot',
              lastActivityAt: '2026-06-01T00:00:00Z',
              archivedAt: null,
              status: 'error',
              reason: 'internal_error',
            },
          ],
          truncated: true,
        })
      );

    const el = await mountDialog({ mode: 'direct' });
    (el.shadowRoot!.querySelector('[data-bulk-preview-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-preview]')).not.toBeNull();
    });
    (el.shadowRoot!.querySelector('[data-bulk-confirm-btn]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-bulk-results-truncated]')).not.toBeNull();
    });

    const note =
      el.shadowRoot!.querySelector('[data-bulk-results-truncated]')?.textContent?.trim() ?? '';
    expect(note).toContain('Some conversations could not be processed');
    expect(note).not.toContain('run cleanup again');
  });
});
