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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

import { showToast } from '../../utils/toast.js';
import type { Project } from '../../shared/types.js';
import type { ProjectWorkspaceMigration } from '../../client/workspace-migration.js';
import type { ScionWorkspaceMigrationDialog } from './workspace-migration-dialog.js';
import {
  WORKSPACE_MIGRATION_COMPLETED_EVENT,
  WORKSPACE_MIGRATION_UPDATED_EVENT,
} from './workspace-migration-dialog.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeProject(overrides: Partial<Project> = {}): Project {
  return {
    id: 'proj-1',
    name: 'Shared Project',
    slug: 'shared-project',
    path: '/workspace',
    status: 'active',
    agentCount: 2,
    projectType: 'hub-managed',
    _capabilities: { actions: ['read', 'update'] },
    ...overrides,
  };
}

function makeMigration(
  overrides: Partial<ProjectWorkspaceMigration> = {}
): ProjectWorkspaceMigration {
  return {
    id: 'mig-1',
    projectId: 'proj-1',
    fromMode: 'shared-plain',
    toMode: 'clone-per-agent',
    gitRemote: 'https://github.com/org/repo',
    defaultBranch: 'main',
    preserveAs: 'orig-workspace',
    state: 'claimed',
    step: 'claimed',
    createdAt: '2026-12-04T08:00:00Z',
    updatedAt: '2026-12-04T08:00:00Z',
    ...overrides,
  };
}

async function mountDialog(opts: {
  project?: Project;
  runningAgentCount?: number;
  totalAgentCount?: number;
}): Promise<ScionWorkspaceMigrationDialog> {
  const el = document.createElement(
    'scion-workspace-migration-dialog'
  ) as ScionWorkspaceMigrationDialog;
  el.project = opts.project ?? makeProject();
  el.runningAgentCount = opts.runningAgentCount ?? 0;
  el.totalAgentCount = opts.totalAgentCount ?? 0;
  el.pollIntervalMs = 20;
  el.dryRunDebounceMs = 0;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

describe('scion-workspace-migration-dialog', () => {
  beforeAll(async () => {
    await import('./workspace-migration-dialog.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('defaults reincarnate scope to running when runningAgentCount > 0 and none when 0', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(jsonResponse({ preflight: [] })))
    );

    const elRunning = await mountDialog({ runningAgentCount: 2, totalAgentCount: 3 });
    elRunning.show();
    await elRunning.updateComplete;
    const groupRunning = elRunning.shadowRoot?.querySelector(
      '[data-reincarnate-group]'
    ) as HTMLInputElement;
    expect(groupRunning.value).toBe('running');

    const elNone = await mountDialog({ runningAgentCount: 0, totalAgentCount: 3 });
    elNone.show();
    await elNone.updateComplete;
    const groupNone = elNone.shadowRoot?.querySelector(
      '[data-reincarnate-group]'
    ) as HTMLInputElement;
    expect(groupNone.value).toBe('none');
  });

  it('shows read-only remote for git shared projects and runs dryRun immediately', async () => {
    const fetchMock = vi.fn(() => Promise.resolve(jsonResponse({ preflight: [] })));
    vi.stubGlobal('fetch', fetchMock);

    const el = await mountDialog({
      project: makeProject({
        gitRemote: 'https://github.com/org/existing',
        labels: { 'scion.dev/workspace-mode': 'shared' },
      }),
    });
    el.show();
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(1);
    });
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-readonly-remote]')?.textContent).toContain(
      'https://github.com/org/existing'
    );
    expect(el.shadowRoot?.querySelector('[data-remote-input]')).toBeNull();
  });

  it('validates remote URL client-side and blocks submit until valid, dryRun ok, and confirmed', async () => {
    const fetchMock = vi.fn(() => Promise.resolve(jsonResponse({ preflight: [] })));
    vi.stubGlobal('fetch', fetchMock);

    const el = await mountDialog({});
    el.show();
    await el.updateComplete;

    const remoteInput = el.shadowRoot?.querySelector('[data-remote-input]') as HTMLInputElement;
    const submitBtn = () =>
      el.shadowRoot?.querySelector('[data-migrate-submit]') as HTMLElement & {
        disabled: boolean;
      };

    expect(submitBtn().hasAttribute('disabled')).toBe(true);

    // Enter invalid remote
    remoteInput.value = 'not a url';
    remoteInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-remote-error]')).not.toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();

    // Enter valid remote -> triggers dryRun
    remoteInput.value = 'https://github.com/org/repo';
    remoteInput.dispatchEvent(new Event('sl-input'));
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(1);
      expect(el.shadowRoot?.querySelector('.status-ok')).not.toBeNull();
    });
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-remote-error]')).toBeNull();
    // Still disabled until checkbox confirmed
    expect(submitBtn().hasAttribute('disabled')).toBe(true);

    // Check confirmation checkbox -> enabled
    const checkbox = el.shadowRoot?.querySelector('[data-confirm-checkbox]') as HTMLInputElement;
    checkbox.checked = true;
    checkbox.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    expect(submitBtn().hasAttribute('disabled')).toBe(false);
  });

  it('orders blocks before warnings, collapses ok checks with neutral copy and no remediation, and renders unknown checks generically', async () => {
    // Realistic full preflight list (all slice 1 + slice 2 check codes, mixed statuses,
    // deliberately returned with ok rows first as the real hub does).
    const fetchMock = vi.fn(() =>
      Promise.resolve(
        jsonResponse({
          preflight: [
            { check: 'linked_project', status: 'ok' },
            { check: 'not_shared_workspace', status: 'ok' },
            { check: 'remote_invalid', status: 'ok' },
            { check: 'branch_missing', status: 'ok' },
            { check: 'migration_active', status: 'ok' },
            { check: 'storage_migration_running', status: 'ok' },
            { check: 'agents_transitioning', status: 'ok' },
            { check: 'running_unsupported_runtime', status: 'ok' },
            { check: 'source_missing', status: 'ok' },
            { check: 'cross_filesystem', status: 'ok' },
            { check: 'permissions_irregular', status: 'ok' },
            { check: 'uncommitted_changes', status: 'warn', detail: '3 dirty files' },
            { check: 'unpushed_commits', status: 'warn', detail: '1 unpushed commit' },
            { check: 'local_backend_single_broker', status: 'warn', detail: 'local only' },
            { check: 'future_unknown_check', status: 'warn', detail: 'custom detail' },
            { check: 'remote_unreachable', status: 'block', detail: '403 from remote' },
            { check: 'preserve_dir_conflict', status: 'block', detail: 'orig-workspace exists' },
          ],
        })
      )
    );
    vi.stubGlobal('fetch', fetchMock);

    const el = await mountDialog({});
    el.show();
    await el.updateComplete;

    const remoteInput = el.shadowRoot?.querySelector('[data-remote-input]') as HTMLInputElement;
    remoteInput.value = 'https://github.com/org/repo';
    remoteInput.dispatchEvent(new Event('sl-input'));

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('.check-item').length).toBe(17);
    });
    await el.updateComplete;

    // Actionable list renders blocks FIRST, then warnings (never pushed below ok rows)
    const actionableItems = Array.from(
      el.shadowRoot?.querySelectorAll('[data-actionable-checks] .check-item') ?? []
    );
    expect(actionableItems.map((n) => n.getAttribute('data-check-status'))).toEqual([
      'block',
      'block',
      'warn',
      'warn',
      'warn',
      'warn',
    ]);

    const unreachable = el.shadowRoot?.querySelector('[data-check-code="remote_unreachable"]');
    expect(unreachable?.classList.contains('status-block')).toBe(true);
    expect(unreachable?.textContent).toContain('Git remote could not be reached');
    expect(
      unreachable?.querySelector('a[href="/projects/proj-1/integrations/github"]')?.textContent
    ).toBe('GitHub App');
    expect(
      unreachable?.querySelector('a[href="/projects/proj-1/integrations/scm"]')?.textContent
    ).toBe('Git SSH key');
    expect(
      unreachable?.querySelector('a[href="/projects/proj-1/settings?tab=secrets"]')?.textContent
    ).toBe('Project secrets');
    expect(
      el.shadowRoot?.querySelector('[data-preflight-section]')?.getAttribute('aria-live')
    ).toBe('polite');

    // preserve_dir_conflict reveals rename field prefilled with orig-workspace-2 and has rename button
    const conflict = el.shadowRoot?.querySelector('[data-check-code="preserve_dir_conflict"]');
    expect(conflict?.querySelector('sl-button')?.textContent).toContain(
      'Use another directory name'
    );
    const preserveInput = el.shadowRoot?.querySelector(
      '[data-preserve-as-input]'
    ) as HTMLInputElement | null;
    expect(preserveInput).not.toBeNull();
    expect(preserveInput?.value).toBe('orig-workspace-2');

    // Warning in amber
    const dirty = el.shadowRoot?.querySelector('[data-check-code="uncommitted_changes"]');
    expect(dirty?.classList.contains('status-warn')).toBe(true);
    expect(dirty?.textContent).toContain('3 dirty files');

    // Unknown check rendered generically
    const unknown = el.shadowRoot?.querySelector('[data-check-code="future_unknown_check"]');
    expect(unknown?.textContent).toContain('Future unknown check');
    expect(unknown?.textContent).toContain('custom detail');

    // Passing (ok) checks are collapsed in a disclosure with neutral positive copy and ZERO remediation
    const disclosure = el.shadowRoot?.querySelector('[data-passed-checks-disclosure]');
    expect(disclosure?.getAttribute('summary')).toBe('11 checks passed');
    const okItems = Array.from(
      el.shadowRoot?.querySelectorAll('[data-passed-checks-list] .check-item') ?? []
    );
    expect(okItems.length).toBe(11);
    for (const okItem of okItems) {
      expect(okItem.classList.contains('status-ok')).toBe(true);
      expect(okItem.querySelectorAll('a, sl-button').length).toBe(0);
    }
    expect(
      el.shadowRoot?.querySelector('[data-check-code="remote_invalid"]')?.textContent
    ).toContain('Git remote URL is valid');
    expect(
      el.shadowRoot?.querySelector('[data-check-code="agents_transitioning"]')?.textContent
    ).toContain('No agents are currently transitioning');
    expect(
      el.shadowRoot?.querySelector('[data-check-code="linked_project"]')?.textContent
    ).toContain('Project is hub-managed');

    // Submit remains disabled while blocked even if confirmed
    const checkbox = el.shadowRoot?.querySelector('[data-confirm-checkbox]') as HTMLInputElement;
    checkbox.checked = true;
    checkbox.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    const submitBtn = el.shadowRoot?.querySelector('[data-migrate-submit]');
    expect(submitBtn?.hasAttribute('disabled')).toBe(true);
  });

  it('ignores bubbled sl-hide events from child elements', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(jsonResponse({ preflight: [] })))
    );
    const el = await mountDialog({});
    el.show();
    await el.updateComplete;

    const dialog = el.shadowRoot?.querySelector('sl-dialog') as HTMLElement;
    const child = el.shadowRoot?.querySelector('[data-remote-input]') as HTMLElement;
    child.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(dialog.hasAttribute('open')).toBe(true);

    // Direct sl-hide on the dialog itself closes it
    dialog.dispatchEvent(new CustomEvent('sl-hide', { bubbles: false }));
    await el.updateComplete;
    expect(dialog.hasAttribute('open')).toBe(false);
  });

  it('polls through active states to completed and dispatches completion event', async () => {
    const pollStates: ProjectWorkspaceMigration[] = [
      makeMigration({ state: 'moving', step: 'moving' }),
      makeMigration({ state: 'committing', step: 'committing' }),
      makeMigration({
        state: 'reincarnating',
        step: 'reincarnating',
        reincarnateScope: 'running',
        reincarnations: [
          { agentId: 'ag-1', outcome: 'completed' },
          { agentId: 'ag-2', outcome: 'pending' },
        ],
      }),
      makeMigration({
        state: 'completed',
        step: 'completed',
        reincarnateScope: 'running',
        reincarnations: [
          { agentId: 'ag-1', outcome: 'completed' },
          { agentId: 'ag-2', outcome: 'completed' },
        ],
      }),
    ];
    let pollIdx = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const href = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (href.endsWith('/workspace-migrations') && init?.method === 'POST') {
          const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
            dryRun?: boolean;
          };
          if (body.dryRun) {
            return Promise.resolve(jsonResponse({ preflight: [] }));
          }
          return Promise.resolve(
            jsonResponse(
              { migration: makeMigration({ state: 'claimed', reincarnateScope: 'running' }) },
              202
            )
          );
        }
        if (href.endsWith('/workspace-migrations/latest')) {
          const next = pollStates[Math.min(pollIdx++, pollStates.length - 1)];
          return Promise.resolve(jsonResponse({ migration: next }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    const el = await mountDialog({ runningAgentCount: 2, totalAgentCount: 2 });
    const completedSpy = vi.fn();
    el.addEventListener(WORKSPACE_MIGRATION_COMPLETED_EVENT, completedSpy);

    el.show();
    await el.updateComplete;

    const remoteInput = el.shadowRoot?.querySelector('[data-remote-input]') as HTMLInputElement;
    remoteInput.value = 'https://github.com/org/repo';
    remoteInput.dispatchEvent(new Event('sl-input'));
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('.status-ok')).not.toBeNull();
    });

    const checkbox = el.shadowRoot?.querySelector('[data-confirm-checkbox]') as HTMLInputElement;
    checkbox.checked = true;
    checkbox.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    const submitBtn = el.shadowRoot?.querySelector('[data-migrate-submit]') as HTMLElement;
    submitBtn.click();

    await vi.waitFor(
      () => {
        expect(completedSpy).toHaveBeenCalledTimes(1);
      },
      { timeout: 3000 }
    );
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('sl-dialog')?.hasAttribute('open')).toBe(false);
  });

  it('handles completed_with_warnings with failed/skipped agents and Retry button', async () => {
    let reincarnateCalled = false;
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const href = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (href.endsWith('/mig-1/reincarnate') && init?.method === 'POST') {
          reincarnateCalled = true;
          return Promise.resolve(
            jsonResponse(
              {
                migration: makeMigration({
                  state: 'completed',
                  reincarnateScope: 'running',
                  reincarnations: [
                    { agentId: 'ag-1', outcome: 'completed' },
                    { agentId: 'ag-2', outcome: 'completed' },
                  ],
                }),
              },
              202
            )
          );
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    const el = await mountDialog({});
    const completedSpy = vi.fn();
    el.addEventListener(WORKSPACE_MIGRATION_COMPLETED_EVENT, completedSpy);

    el.show(
      makeMigration({
        state: 'completed_with_warnings',
        reincarnateScope: 'running',
        reincarnations: [
          { agentId: 'ag-1', outcome: 'failed', detail: 'broker offline' },
          { agentId: 'ag-2', outcome: 'skipped', detail: 'permission denied' },
        ],
      })
    );
    await el.updateComplete;

    const listText = el.shadowRoot?.querySelector('[data-reincarnation-list]')?.textContent ?? '';
    expect(listText).toContain('ag-1');
    expect(listText).toContain('broker offline');
    expect(listText).toContain('ag-2');
    expect(listText).toContain('permission denied');

    const retryBtn = el.shadowRoot?.querySelector('[data-retry-reincarnate]') as HTMLElement;
    expect(retryBtn).not.toBeNull();
    retryBtn.click();

    await vi.waitFor(() => {
      expect(reincarnateCalled).toBe(true);
      expect(completedSpy).toHaveBeenCalledTimes(1);
    });
  });

  it('renders failed error mapping with hub-emitted step==state and needs_attention update event', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            migration: makeMigration({
              state: 'failed',
              step: 'failed',
              errorCode: 'move_failed',
              errorDetail: 'rename EACCES',
            }),
          })
        )
      )
    );

    const el = await mountDialog({});
    el.show(makeMigration({ state: 'moving' }));
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-migration-failed]')).not.toBeNull();
    });
    const failedText = el.shadowRoot?.querySelector('[data-migration-failed]')?.textContent ?? '';
    expect(failedText).toContain('Moving the workspace directory failed.');
    expect(failedText).toContain('rename EACCES');
    expect(failedText).toContain('Nothing was changed.');
    expect(
      el.shadowRoot?.querySelector('[data-step="checking"]')?.getAttribute('data-step-status')
    ).toBe('done');
    expect(
      el.shadowRoot?.querySelector('[data-step="moving"]')?.getAttribute('data-step-status')
    ).toBe('error');

    // Now test needs_attention (hub emits step: 'needs_attention')
    const updatedSpy = vi.fn();
    el.addEventListener(WORKSPACE_MIGRATION_UPDATED_EVENT, updatedSpy);
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            migration: makeMigration({
              state: 'needs_attention',
              step: 'needs_attention',
              errorCode: 'rollback_failed',
              errorDetail: 'src=/a dest=/b',
            }),
          })
        )
      )
    );
    el.show(makeMigration({ state: 'rolling_back' }));
    await vi.waitFor(() => {
      expect(updatedSpy).toHaveBeenCalledTimes(1);
    });
    expect(el.shadowRoot?.querySelector('[data-migration-needs-attention]')?.textContent).toContain(
      'src=/a dest=/b'
    );
    expect(
      el.shadowRoot?.querySelector('[data-step="moving"]')?.getAttribute('data-step-status')
    ).toBe('error');
    expect(
      el.shadowRoot?.querySelector('[data-migration-progress]')?.getAttribute('aria-live')
    ).toBe('polite');
  });

  it('stops polling and ignores in-flight responses after disconnect', async () => {
    let resolvePoll!: (res: Response) => void;
    let pollCalls = 0;
    const fetchMock = vi.fn(() => {
      pollCalls++;
      return new Promise<Response>((resolve) => {
        resolvePoll = resolve;
      });
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mountDialog({});
    const completedSpy = vi.fn();
    el.addEventListener(WORKSPACE_MIGRATION_COMPLETED_EVENT, completedSpy);
    const toastSpy = vi.mocked(showToast);
    toastSpy.mockClear();

    el.show(makeMigration({ state: 'moving' }));
    await vi.waitFor(() => {
      expect(pollCalls).toBe(1);
    });

    // Disconnect while pollLatest() is still in flight
    el.remove();

    // Resolve the stale in-flight poll with an active state (must not reschedule)
    resolvePoll(jsonResponse({ migration: makeMigration({ state: 'committing' }) }));
    await new Promise((r) => setTimeout(r, 60));

    expect(pollCalls).toBe(1);
    expect(completedSpy).not.toHaveBeenCalled();
    expect(toastSpy).not.toHaveBeenCalled();
  });

  it('ignores stale in-flight poll response after close-then-reopen in form view', async () => {
    let resolvePoll!: (res: Response) => void;
    let pollCalls = 0;
    const fetchMock = vi.fn(() => {
      pollCalls++;
      return new Promise<Response>((resolve) => {
        resolvePoll = resolve;
      });
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = await mountDialog({});
    el.show(makeMigration({ state: 'moving' }));
    await vi.waitFor(() => {
      expect(pollCalls).toBe(1);
    });

    // Close and immediately reopen in form view while prior poll is still pending
    el.hide();
    el.show();
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-remote-input]')).not.toBeNull();

    // Resolve the stale poll with completed — must not close or hijack the reopened form
    resolvePoll(jsonResponse({ migration: makeMigration({ state: 'completed' }) }));
    await new Promise((r) => setTimeout(r, 60));
    await el.updateComplete;

    expect(pollCalls).toBe(1);
    expect(el.shadowRoot?.querySelector('sl-dialog')?.hasAttribute('open')).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-remote-input]')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('[data-migration-progress]')).toBeNull();
  });

  it('keeps dialog open and reports skipped agents when completed migration has skipped reincarnations', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            migration: makeMigration({
              state: 'completed',
              step: 'completed',
              reincarnateScope: 'running',
              reincarnations: [
                { agentId: 'ag-1', outcome: 'completed' },
                {
                  agentId: 'ag-2',
                  outcome: 'skipped',
                  detail: 'forbidden: missing agent.reincarnate',
                },
              ],
            }),
          })
        )
      )
    );

    const el = await mountDialog({});
    const completedSpy = vi.fn();
    el.addEventListener(WORKSPACE_MIGRATION_COMPLETED_EVENT, completedSpy);

    el.show(makeMigration({ state: 'reincarnating', reincarnateScope: 'running' }));
    await vi.waitFor(() => {
      expect(completedSpy).toHaveBeenCalledTimes(1);
    });
    await el.updateComplete;

    // Dialog stays open to report skipped agents
    expect(el.shadowRoot?.querySelector('sl-dialog')?.hasAttribute('open')).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-completed-with-skipped]')).not.toBeNull();
    const listText = el.shadowRoot?.querySelector('[data-reincarnation-list]')?.textContent ?? '';
    expect(listText).toContain('ag-2');
    expect(listText).toContain('forbidden: missing agent.reincarnate');
    expect(listText).not.toContain('ag-1');
    // No Retry button since skipping is a permissions outcome, not a failure
    expect(el.shadowRoot?.querySelector('[data-retry-reincarnate]')).toBeNull();
  });

  it('renders errorCode and errorDetail on completed_with_warnings (reincarnate_requires_user)', async () => {
    const el = await mountDialog({});
    el.show(
      makeMigration({
        state: 'completed_with_warnings',
        reincarnateScope: 'all',
        errorCode: 'reincarnate_requires_user',
        errorDetail:
          'migration committed during background recovery without a user context; trigger batch reincarnation manually',
      })
    );
    await el.updateComplete;

    const alertText =
      el.shadowRoot?.querySelector('[data-completed-with-warnings]')?.textContent ?? '';
    expect(alertText).toContain('background recovery without a user context');
    expect(alertText).toContain('trigger batch reincarnation manually');
    expect(el.shadowRoot?.querySelector('[data-retry-reincarnate]')).not.toBeNull();
  });

  it('dispatches WORKSPACE_MIGRATION_UPDATED_EVENT on 202 start and active state transitions', async () => {
    const pollStates: ProjectWorkspaceMigration[] = [
      makeMigration({ state: 'moving', step: 'moving' }),
      makeMigration({ state: 'committing', step: 'committing' }),
    ];
    let pollIdx = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const href = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (href.endsWith('/workspace-migrations') && init?.method === 'POST') {
          const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
            dryRun?: boolean;
          };
          if (body.dryRun) {
            return Promise.resolve(jsonResponse({ preflight: [] }));
          }
          return Promise.resolve(
            jsonResponse({ migration: makeMigration({ state: 'claimed', step: 'claimed' }) }, 202)
          );
        }
        if (href.endsWith('/workspace-migrations/latest')) {
          const next = pollStates[Math.min(pollIdx++, pollStates.length - 1)];
          return Promise.resolve(jsonResponse({ migration: next }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      })
    );

    const el = await mountDialog({});
    const observedStates: string[] = [];
    el.addEventListener(WORKSPACE_MIGRATION_UPDATED_EVENT, (e: Event) => {
      const detail = (e as CustomEvent<{ migration: ProjectWorkspaceMigration }>).detail;
      observedStates.push(detail.migration.state);
    });

    el.show();
    await el.updateComplete;
    const remoteInput = el.shadowRoot?.querySelector('[data-remote-input]') as HTMLInputElement;
    remoteInput.value = 'https://github.com/org/repo';
    remoteInput.dispatchEvent(new Event('sl-input'));
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('.status-ok')).not.toBeNull();
    });
    const checkbox = el.shadowRoot?.querySelector('[data-confirm-checkbox]') as HTMLInputElement;
    checkbox.checked = true;
    checkbox.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-migrate-submit]') as HTMLElement).click();

    await vi.waitFor(
      () => {
        expect(observedStates).toEqual(['claimed', 'moving', 'committing']);
      },
      { timeout: 3000 }
    );
    el.hide();
  });

  it('infers failed step from commit_* errorCode and from last observed active step for unknown errorCode', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            migration: makeMigration({
              state: 'failed',
              step: 'failed',
              errorCode: 'commit_failed',
              errorDetail: 'db deadlock',
            }),
          })
        )
      )
    );
    const el = await mountDialog({});
    el.show(makeMigration({ state: 'committing' }));
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-migration-failed]')).not.toBeNull();
    });
    expect(
      el.shadowRoot?.querySelector('[data-step="moving"]')?.getAttribute('data-step-status')
    ).toBe('done');
    expect(
      el.shadowRoot?.querySelector('[data-step="committing"]')?.getAttribute('data-step-status')
    ).toBe('error');

    // Unknown errorCode falls back to last active step observed while polling ('committing')
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            migration: makeMigration({
              state: 'failed',
              step: 'failed',
              errorCode: 'unexpected_hub_error',
            }),
          })
        )
      )
    );
    el.show(makeMigration({ state: 'committing' }));
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-migration-failed]')?.textContent).toContain(
        'Unexpected hub error'
      );
    });
    expect(
      el.shadowRoot?.querySelector('[data-step="committing"]')?.getAttribute('data-step-status')
    ).toBe('error');
  });

  it('re-runs dryRun automatically once after auto-prefilling orig-workspace-2 on preserve_dir_conflict', async () => {
    const requestedPreserveAs: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((_url: string | URL | Request, init?: RequestInit) => {
        const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
          preserveAs?: string;
        };
        const name = body.preserveAs ?? 'orig-workspace';
        requestedPreserveAs.push(name);
        if (name === 'orig-workspace') {
          return Promise.resolve(
            jsonResponse({
              preflight: [
                {
                  check: 'preserve_dir_conflict',
                  status: 'block',
                  detail: 'orig-workspace exists',
                },
              ],
            })
          );
        }
        return Promise.resolve(
          jsonResponse({
            preflight: [{ check: 'preserve_dir_conflict', status: 'ok' }],
          })
        );
      })
    );

    const el = await mountDialog({});
    el.show();
    await el.updateComplete;
    const remoteInput = el.shadowRoot?.querySelector('[data-remote-input]') as HTMLInputElement;
    remoteInput.value = 'https://github.com/org/repo';
    remoteInput.dispatchEvent(new Event('sl-input'));

    await vi.waitFor(() => {
      expect(requestedPreserveAs).toEqual(['orig-workspace', 'orig-workspace-2']);
      expect(el.shadowRoot?.querySelector('[data-passed-checks-disclosure]')).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-actionable-checks]')).toBeNull();
  });
});
