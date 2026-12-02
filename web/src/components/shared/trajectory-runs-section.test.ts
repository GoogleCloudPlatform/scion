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

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import type {
  ScionTrajectoryRunsSection,
  TrajectoryViewSessionDetail,
} from './trajectory-runs-section.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-trajectory-runs-section', () => {
  let container: HTMLElement;
  let fetchMock: ReturnType<typeof vi.fn<(input: string) => Promise<Response>>>;

  beforeAll(async () => {
    await import('./trajectory-runs-section.js');
  }, 30_000);

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    fetchMock = vi.fn<(input: string) => Promise<Response>>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    container.remove();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('renders all 5 conversion statuses honestly (nothing reads as zero) plus truncated banner', async () => {
    fetchMock.mockImplementation((input: string) => {
      if (input === '/api/v1/agents/agent-1/trajectory/runs') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            truncated: true,
            runs: [
              {
                run_id: 'run-conv',
                harness: 'claude',
                conversion_status: 'converted',
                parser_version: 'p1',
                inventory_seq: 4,
                segment_count: 6,
                raw_bytes: 12000,
                last_committed_at: '2026-12-01T00:00:00Z',
              },
              {
                run_id: 'run-pend',
                harness: 'claude',
                conversion_status: 'pending',
                segment_count: 2,
                raw_bytes: 4096,
              },
              {
                run_id: 'run-fail',
                harness: 'claude',
                conversion_status: 'parse_failed',
                parser_version: 'p1',
                inventory_seq: 2,
                segment_count: 3,
                raw_bytes: 2048,
              },
              {
                run_id: 'run-noconv',
                harness: 'generic',
                conversion_status: 'no_converter',
                segment_count: 1,
                raw_bytes: 512,
              },
              {
                run_id: 'run-unk',
                harness: 'claude',
                conversion_status: 'unknown',
                segment_count: 1,
                raw_bytes: 256,
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs/run-conv/sessions') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            run_id: 'run-conv',
            harness: 'claude',
            conversion_status: 'converted',
            parser_version: 'p1',
            inventory_seq: 4,
            atif_schema_version: 'ATIF-v1.8',
            file_format: 'json',
            converted_at: '2026-12-01T00:05:00Z',
            attribution_conflicts: 2,
            attribution_incomplete: true,
            sessions: [
              {
                session_id: 'sess-main',
                native_relative_path: '.claude/projects/ws/main.jsonl',
                is_subagent: false,
                parent_session_id: null,
                step_count: 42,
                normalize_status: 'ok',
                parse_error_count: 0,
                has_atif: true,
                parser_version: 'p1',
                inventory_seq: 4,
                atif_schema_version: 'ATIF-v1.8',
                file_format: 'json',
              },
              {
                session_id: 'sess-bad',
                native_relative_path: '.claude/projects/ws/bad.jsonl',
                is_subagent: true,
                parent_session_id: 'sess-main',
                step_count: 0,
                normalize_status: 'failed',
                parse_error_count: 3,
                first_error: '<img src=x onerror=alert(1)> invalid json line 9',
                has_atif: false,
                parser_version: 'p1',
                inventory_seq: 4,
                atif_schema_version: 'ATIF-v1.8',
                file_format: 'json',
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs/run-fail/sessions') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            run_id: 'run-fail',
            conversion_status: 'parse_failed',
            parser_version: 'p1',
            inventory_seq: 2,
            failure_reason: '<script>alert(1)</script> corrupt segment checksum',
            sessions: [],
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${input}`));
    });

    const el = document.createElement(
      'scion-trajectory-runs-section'
    ) as ScionTrajectoryRunsSection;
    el.agentId = 'agent-1';
    container.appendChild(el);
    await el.loadIfNeeded();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelectorAll('[data-testid="trajectory-session-row"]').length).toBe(
        2
      );
      expect(el.shadowRoot!.querySelector('[data-testid="run-failure-reason"]')).not.toBeNull();
    });

    // Truncated banner present
    expect(
      el.shadowRoot!.querySelector('[data-testid="trajectory-runs-truncated"]')
    ).not.toBeNull();

    // All 5 runs rendered with distinct statuses
    const runCards = el.shadowRoot!.querySelectorAll('[data-testid="trajectory-converted-run"]');
    expect(runCards.length).toBe(5);

    // Non-converted states render honest messages and never say "0 sessions"
    const pendingEl = el.shadowRoot!.querySelector('[data-testid="run-status-pending"]');
    expect(pendingEl?.textContent).toContain('Conversion pending');
    expect(pendingEl?.textContent).not.toContain('0 sessions');

    const failedEl = el.shadowRoot!.querySelector('[data-testid="run-status-parse-failed"]');
    expect(failedEl?.textContent).toContain('Conversion failed');
    expect(failedEl?.textContent).toContain('<script>alert(1)</script> corrupt segment checksum');
    expect(failedEl?.textContent).not.toContain('0 sessions');

    const noConvEl = el.shadowRoot!.querySelector('[data-testid="run-status-no-converter"]');
    expect(noConvEl?.textContent).toContain('No ATIF converter');
    expect(noConvEl?.textContent).toContain('generic');
    expect(noConvEl?.textContent).not.toContain('0 sessions');

    const unkEl = el.shadowRoot!.querySelector('[data-testid="run-status-unknown"]');
    expect(unkEl?.textContent).toContain('could not be determined');
    expect(unkEl?.textContent).not.toContain('0 sessions');

    // Attribution warnings rendered
    expect(
      el
        .shadowRoot!.querySelector('[data-testid="run-attribution-conflicts"]')
        ?.textContent?.replace(/\s+/g, ' ')
    ).toContain('2 attribution conflicts');
    expect(
      el.shadowRoot!.querySelector('[data-testid="run-attribution-incomplete"]')?.textContent
    ).toContain('Attribution incomplete');

    // Hostile strings in failure_reason and first_error rendered inert
    expect(el.shadowRoot!.querySelector('script')).toBeNull();
    expect(el.shadowRoot!.querySelector('img')).toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-testid="session-first-error"]')?.textContent
    ).toContain('<img src=x onerror=alert(1)>');

    // Session without ATIF disables View and Download ATIF
    const rows = el.shadowRoot!.querySelectorAll('[data-testid="trajectory-session-row"]');
    const goodView = rows[0].querySelector('[data-testid="session-view-btn"]') as HTMLElement & {
      disabled?: boolean;
    };
    const badView = rows[1].querySelector('[data-testid="session-view-btn"]') as HTMLElement & {
      disabled?: boolean;
    };
    const badDl = rows[1].querySelector('[data-testid="session-download-btn"]') as HTMLElement & {
      disabled?: boolean;
    };
    expect(goodView.hasAttribute('disabled')).toBe(false);
    expect(badView.hasAttribute('disabled')).toBe(true);
    expect(badDl.hasAttribute('disabled')).toBe(true);
  });

  it('paginates runs and sessions via opaque cursors', async () => {
    fetchMock.mockImplementation((input: string) => {
      if (input === '/api/v1/agents/agent-1/trajectory/runs') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            next_cursor: 'opaque-runs-p2',
            runs: [
              {
                run_id: 'run-1',
                harness: 'claude',
                conversion_status: 'converted',
                parser_version: 'p1',
                inventory_seq: 1,
                segment_count: 1,
                raw_bytes: 100,
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs?cursor=opaque-runs-p2') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            runs: [
              {
                run_id: 'run-2',
                harness: 'claude',
                conversion_status: 'pending',
                segment_count: 1,
                raw_bytes: 100,
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            run_id: 'run-1',
            conversion_status: 'converted',
            parser_version: 'p1',
            inventory_seq: 1,
            next_cursor: 'opaque-sess-p2',
            sessions: [
              {
                session_id: 's1',
                native_relative_path: 's1.jsonl',
                is_subagent: false,
                parent_session_id: null,
                step_count: 5,
                normalize_status: 'ok',
                parse_error_count: 0,
                has_atif: true,
                parser_version: 'p1',
                inventory_seq: 1,
                atif_schema_version: 'ATIF-v1.8',
                file_format: 'json',
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions?cursor=opaque-sess-p2') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            run_id: 'run-1',
            conversion_status: 'converted',
            parser_version: 'p1',
            inventory_seq: 1,
            sessions: [
              {
                session_id: 's2',
                native_relative_path: 's2.jsonl',
                is_subagent: false,
                parent_session_id: null,
                step_count: 8,
                normalize_status: 'ok',
                parse_error_count: 0,
                has_atif: true,
                parser_version: 'p1',
                inventory_seq: 1,
                atif_schema_version: 'ATIF-v1.8',
                file_format: 'json',
              },
            ],
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${input}`));
    });

    const el = document.createElement(
      'scion-trajectory-runs-section'
    ) as ScionTrajectoryRunsSection;
    el.agentId = 'agent-1';
    container.appendChild(el);
    await el.loadIfNeeded();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelectorAll('[data-testid="trajectory-session-row"]').length).toBe(
        1
      );
    });

    // Load more sessions
    const moreSessionsBtn = el.shadowRoot!.querySelector(
      '[data-testid="run-sessions-load-more-btn"]'
    ) as HTMLElement;
    moreSessionsBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelectorAll('[data-testid="trajectory-session-row"]').length).toBe(
        2
      );
    });

    // Load more runs
    const moreRunsBtn = el.shadowRoot!.querySelector(
      '[data-testid="trajectory-runs-load-more-btn"]'
    ) as HTMLElement;
    moreRunsBtn.click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelectorAll('[data-testid="trajectory-converted-run"]').length
      ).toBe(2);
    });
  });

  it('emits trajectory-view-session on View and uses signed URL for Download ATIF', async () => {
    fetchMock.mockImplementation((input: string) => {
      if (input === '/api/v1/agents/agent-1/trajectory/runs') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            runs: [
              {
                run_id: 'run-1',
                harness: 'claude',
                conversion_status: 'converted',
                parser_version: 'p2',
                inventory_seq: 7,
                segment_count: 1,
                raw_bytes: 500,
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            run_id: 'run-1',
            conversion_status: 'converted',
            parser_version: 'p2',
            inventory_seq: 7,
            sessions: [
              {
                session_id: 'sess-dl',
                native_relative_path: 'sess-dl.jsonl',
                is_subagent: false,
                parent_session_id: null,
                step_count: 12,
                normalize_status: 'ok',
                parse_error_count: 0,
                has_atif: true,
                parser_version: 'p2',
                inventory_seq: 7,
                atif_schema_version: 'ATIF-v1.8',
                file_format: 'json',
              },
            ],
          })
        );
      }
      if (
        input ===
        '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions/sess-dl/download?parser_version=p2&inventory_seq=7'
      ) {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            run_id: 'run-1',
            session_id: 'sess-dl',
            parser_version: 'p2',
            inventory_seq: 7,
            atif_schema_version: 'ATIF-v1.8',
            file_format: 'json',
            content_encoding: 'gzip',
            url: 'https://storage.example/signed-atif?sig=tok',
            method: 'GET',
            expires_at: '2026-12-01T02:00:00Z',
            content_type: 'application/gzip',
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${input}`));
    });

    const el = document.createElement(
      'scion-trajectory-runs-section'
    ) as ScionTrajectoryRunsSection;
    el.agentId = 'agent-1';
    const triggerSpy = vi
      .spyOn(
        el as unknown as { triggerBrowserDownload: (u: string, f: string) => void },
        'triggerBrowserDownload'
      )
      .mockImplementation(() => {});

    let viewedDetail: TrajectoryViewSessionDetail | null = null;
    el.addEventListener('trajectory-view-session', (e: Event) => {
      viewedDetail = (e as CustomEvent<TrajectoryViewSessionDetail>).detail;
    });

    container.appendChild(el);
    await el.loadIfNeeded();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="session-view-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="session-view-btn"]') as HTMLElement).click();
    expect(viewedDetail).not.toBeNull();
    expect(viewedDetail!.runId).toBe('run-1');
    expect(viewedDetail!.session.session_id).toBe('sess-dl');

    (el.shadowRoot!.querySelector('[data-testid="session-download-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(triggerSpy).toHaveBeenCalledWith(
        'https://storage.example/signed-atif?sig=tok',
        'sess-dl.atif.json.gz'
      );
    });
  });

  it('renders empty state and handles 403/404 responses cleanly', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResponse({ agent_id: 'agent-1', project_id: 'proj-1', runs: [] })
    );
    const el = document.createElement(
      'scion-trajectory-runs-section'
    ) as ScionTrajectoryRunsSection;
    el.agentId = 'agent-1';
    container.appendChild(el);
    await el.loadIfNeeded();
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="trajectory-runs-empty"]')).not.toBeNull();

    // 403 Forbidden
    fetchMock.mockResolvedValueOnce(jsonResponse({ error: { message: 'denied' } }, 403));
    await el.loadRuns();
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="trajectory-runs-forbidden"]')
    ).not.toBeNull();
    expect(
      el
        .shadowRoot!.querySelector('[data-testid="trajectory-runs-refresh-btn"]')
        ?.hasAttribute('disabled')
    ).toBe(true);

    // 404 Not Found
    fetchMock.mockResolvedValueOnce(jsonResponse({ error: { message: 'not found' } }, 404));
    await el.loadRuns();
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="trajectory-runs-unavailable"]')
    ).not.toBeNull();
  });

  it('keeps in-flight sessions loading intact when Load more runs is clicked, while Refresh still discards stale results', async () => {
    let resolveSessions!: (res: Response) => void;
    const sessionsPromise = new Promise<Response>((resolve) => {
      resolveSessions = resolve;
    });

    fetchMock.mockImplementation((input: string) => {
      if (input === '/api/v1/agents/agent-1/trajectory/runs') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            next_cursor: 'runs-p2',
            runs: [
              {
                run_id: 'run-1',
                harness: 'claude',
                conversion_status: 'converted',
                parser_version: 'p1',
                inventory_seq: 1,
                segment_count: 1,
                raw_bytes: 100,
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs?cursor=runs-p2') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            runs: [
              {
                run_id: 'run-2',
                harness: 'claude',
                conversion_status: 'pending',
                segment_count: 1,
                raw_bytes: 100,
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions') {
        return sessionsPromise;
      }
      return Promise.reject(new Error(`Unexpected fetch: ${input}`));
    });

    const el = document.createElement(
      'scion-trajectory-runs-section'
    ) as ScionTrajectoryRunsSection;
    el.agentId = 'agent-1';
    container.appendChild(el);
    await el.loadIfNeeded();
    await el.updateComplete;

    // run-1 sessions request is still in flight; load page 2 of runs now
    expect(el.shadowRoot!.querySelector('[data-testid="run-sessions-loading"]')).not.toBeNull();
    await el.loadRuns('runs-p2');
    await el.updateComplete;
    expect(el.shadowRoot!.querySelectorAll('[data-testid="trajectory-converted-run"]').length).toBe(
      2
    );

    // Now resolve run-1 sessions: spinner must clear and session row must render
    resolveSessions(
      jsonResponse({
        agent_id: 'agent-1',
        project_id: 'proj-1',
        run_id: 'run-1',
        conversion_status: 'converted',
        parser_version: 'p1',
        inventory_seq: 1,
        sessions: [
          {
            session_id: 'sess-after-load-more',
            native_relative_path: 's.jsonl',
            is_subagent: false,
            parent_session_id: null,
            step_count: 7,
            normalize_status: 'ok',
            parse_error_count: 0,
            has_atif: true,
            parser_version: 'p1',
            inventory_seq: 1,
            atif_schema_version: 'ATIF-v1.8',
            file_format: 'json',
          },
        ],
      })
    );

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="run-sessions-loading"]')).toBeNull();
      expect(el.shadowRoot!.querySelectorAll('[data-testid="trajectory-session-row"]').length).toBe(
        1
      );
    });
  });

  it('renders the real non-converted status when a converted run sessions response returns unknown or parse_failed', async () => {
    fetchMock.mockImplementation((input: string) => {
      if (input === '/api/v1/agents/agent-1/trajectory/runs') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            runs: [
              {
                run_id: 'run-race',
                harness: 'claude',
                conversion_status: 'converted',
                parser_version: 'p1',
                inventory_seq: 1,
                segment_count: 1,
                raw_bytes: 100,
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs/run-race/sessions') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            run_id: 'run-race',
            harness: 'claude',
            conversion_status: 'unknown',
            sessions: [],
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${input}`));
    });

    const el = document.createElement(
      'scion-trajectory-runs-section'
    ) as ScionTrajectoryRunsSection;
    el.agentId = 'agent-1';
    container.appendChild(el);
    await el.loadIfNeeded();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="run-status-unknown"]')).not.toBeNull();
    });
    expect(el.shadowRoot!.querySelector('[data-testid="run-sessions-empty"]')).toBeNull();

    // Header badge and run card status attribute must reflect the sessions response status
    const runCard = el.shadowRoot!.querySelector('[data-testid="trajectory-converted-run"]');
    expect(runCard?.getAttribute('data-conversion-status')).toBe('unknown');
    const badge = runCard?.querySelector('[data-testid="run-status-badge"]');
    expect(badge?.textContent?.trim()).toBe('Unknown');
    expect(badge?.getAttribute('variant')).toBe('warning');
    expect(runCard?.querySelector('[data-testid="run-toggle-sessions-btn"]')).toBeNull();
  });

  it('syncs the run header badge to Parse failed when a converted run sessions response reports parse_failed', async () => {
    fetchMock.mockImplementation((input: string) => {
      if (input === '/api/v1/agents/agent-1/trajectory/runs') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            runs: [
              {
                run_id: 'run-race-fail',
                harness: 'claude',
                conversion_status: 'converted',
                parser_version: 'p1',
                inventory_seq: 1,
                segment_count: 1,
                raw_bytes: 100,
              },
            ],
          })
        );
      }
      if (input === '/api/v1/agents/agent-1/trajectory/runs/run-race-fail/sessions') {
        return Promise.resolve(
          jsonResponse({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            run_id: 'run-race-fail',
            harness: 'claude',
            conversion_status: 'parse_failed',
            parser_version: 'p2',
            inventory_seq: 2,
            failure_reason: 'corrupt session manifest',
            sessions: [],
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${input}`));
    });

    const el = document.createElement(
      'scion-trajectory-runs-section'
    ) as ScionTrajectoryRunsSection;
    el.agentId = 'agent-1';
    container.appendChild(el);
    await el.loadIfNeeded();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="run-status-parse-failed"]')
      ).not.toBeNull();
    });

    const runCard = el.shadowRoot!.querySelector('[data-testid="trajectory-converted-run"]');
    expect(runCard?.getAttribute('data-conversion-status')).toBe('parse_failed');
    const badge = runCard?.querySelector('[data-testid="run-status-badge"]');
    expect(badge?.textContent?.trim()).toBe('Parse failed');
    expect(badge?.getAttribute('variant')).toBe('danger');
    expect(runCard?.querySelector('[data-testid="run-failure-reason"]')?.textContent).toContain(
      'corrupt session manifest'
    );
    expect(runCard?.querySelector('[data-testid="run-toggle-sessions-btn"]')).toBeNull();
  });
});
