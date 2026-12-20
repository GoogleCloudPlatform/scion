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

import { gzipSync } from 'node:zlib';
import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import type { ScionTrajectoryAtifViewer } from './trajectory-atif-viewer.js';
import type { TrajectorySessionSummary } from '../../shared/types.js';
import type { AtifTrajectory } from '../../shared/atif-types.js';

function makeSession(overrides: Partial<TrajectorySessionSummary> = {}): TrajectorySessionSummary {
  return {
    session_id: 'sess-1',
    native_relative_path: '.claude/projects/ws/sess-1.jsonl',
    is_subagent: false,
    parent_session_id: null,
    step_count: 2,
    normalize_status: 'ok',
    parse_error_count: 0,
    has_atif: true,
    parser_version: 'p1',
    inventory_seq: 3,
    atif_schema_version: 'ATIF-v1.8',
    file_format: 'json',
    ...overrides,
  };
}

function mockSignedAtifFetch(
  fetchMock: ReturnType<typeof vi.fn>,
  trajectory: AtifTrajectory,
  encoding: 'gzip' | 'identity' = 'gzip'
): void {
  const payload = JSON.stringify(trajectory);
  const body = encoding === 'gzip' ? gzipSync(Buffer.from(payload, 'utf-8')) : payload;

  fetchMock
    .mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          agent_id: 'agent-1',
          run_id: 'run-1',
          session_id: 'sess-1',
          parser_version: 'p1',
          inventory_seq: 3,
          atif_schema_version: 'ATIF-v1.8',
          file_format: 'json',
          content_encoding: encoding,
          url: 'https://storage.example/signed-atif?sig=abc',
          method: 'GET',
          expires_at: '2026-12-01T02:00:00Z',
          content_type: encoding === 'gzip' ? 'application/gzip' : 'application/json',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    )
    .mockResolvedValueOnce(
      new Response(body, {
        status: 200,
        headers: { 'Content-Type': encoding === 'gzip' ? 'application/gzip' : 'application/json' },
      })
    );
}

describe('scion-trajectory-atif-viewer', () => {
  let container: HTMLElement;
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeAll(async () => {
    await import('./trajectory-atif-viewer.js');
  }, 30_000);

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    container.remove();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('fetches gzipped ATIF via signed URL, renders steps, metrics, unknown fields, and embedded subagents', async () => {
    const traj: AtifTrajectory = {
      schema_version: 'ATIF-v1.8',
      session_id: 'sess-1',
      agent: { name: 'claude-code', version: '1.2.3', model_name: 'claude-sonnet-4-5' },
      notes: 'Root note text',
      future_root_field: 'graceful-unknown',
      final_metrics: {
        total_steps: 2,
        total_prompt_tokens: 1500,
        total_cached_tokens: 500,
        total_completion_tokens: 300,
        total_cost_usd: 0.025,
      },
      steps: [
        {
          step_id: 1,
          source: 'user',
          message: 'Please run the tests',
          timestamp: '2026-12-01T00:00:01Z',
        },
        {
          step_id: 2,
          source: 'agent',
          message: 'Running tests now.',
          reasoning_content: 'Need to invoke the test runner.',
          reasoning_effort: 'high',
          metrics: {
            prompt_tokens: 1500,
            cached_tokens: 500,
            completion_tokens: 300,
            cost_usd: 0.025,
          },
          tool_calls: [
            {
              tool_call_id: 'tc-1',
              function_name: 'run_shell',
              arguments: { cmd: 'npm test' },
            },
          ],
          observation: {
            results: [
              {
                source_call_id: 'tc-1',
                content: 'All tests passed',
                subagent_trajectory_ref: [{ trajectory_id: 'sub-traj-1' }],
              },
            ],
          },
          unknown_step_v2: { ok: true },
        },
      ],
      subagent_trajectories: [
        {
          schema_version: 'ATIF-v1.8',
          trajectory_id: 'sub-traj-1',
          agent: { name: 'claude-sub', version: '1.2.3' },
          steps: [
            {
              step_id: 1,
              source: 'agent',
              message: 'Subagent completed work',
            },
          ],
        },
      ],
    };

    mockSignedAtifFetch(fetchMock, traj, 'gzip');

    const el = document.createElement('scion-trajectory-atif-viewer') as ScionTrajectoryAtifViewer;
    container.appendChild(el);
    await el.openSession('agent-1', 'run-1', makeSession());
    await el.updateComplete;

    expect(el.open).toBe(true);
    expect(fetchMock).toHaveBeenNthCalledWith(
      1,
      '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions/sess-1/download?parser_version=p1&inventory_seq=3&mode=view',
      expect.any(Object)
    );
    expect(
      el.shadowRoot!.querySelector('[data-testid="atif-final-metrics"]')?.textContent
    ).toContain('1,500');
    expect(
      el.shadowRoot!.querySelector('[data-testid="atif-final-metrics"]')?.textContent
    ).toContain('$0.03');
    expect(el.shadowRoot!.querySelector('[data-testid="atif-root-extras"]')?.textContent).toContain(
      'graceful-unknown'
    );

    const steps = el.shadowRoot!.querySelectorAll('[data-testid="atif-step"]');
    expect(steps.length).toBe(2);
    expect(steps[1].querySelector('[data-testid="atif-step-metrics"]')?.textContent).toContain(
      'in 1,500 (500 cached)'
    );
    expect(steps[1].querySelector('[data-testid="atif-step-reasoning"]')).not.toBeNull();
    expect(steps[1].querySelector('[data-testid="atif-step-tool-calls"]')).not.toBeNull();
    expect(steps[1].querySelector('[data-testid="atif-step-observations"]')).not.toBeNull();
    expect(steps[1].querySelector('[data-testid="atif-step-extra"]')?.textContent).toContain(
      'unknown_step_v2'
    );

    // Click embedded subagent button -> switches view + shows breadcrumb
    const subBtn = steps[1].querySelector(
      '[data-testid="atif-subagent-embedded-btn"]'
    ) as HTMLElement;
    expect(subBtn).not.toBeNull();
    subBtn.click();
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-testid="atif-subagent-breadcrumb"]')?.textContent
    ).toContain('sub-traj-1');
    expect(
      el.shadowRoot!.querySelector('[data-testid="atif-step-message"]')?.textContent
    ).toContain('Subagent completed work');

    // Back to parent restores root steps
    (el.shadowRoot!.querySelector('[data-testid="atif-subagent-back-btn"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.shadowRoot!.querySelectorAll('[data-testid="atif-step"]').length).toBe(2);
  });

  it('renders XSS-hostile strings completely inert across all ATIF fields', async () => {
    const xss = '<script>window.__xss=1</script><img src=x onerror="window.__xss=2">';
    const traj: AtifTrajectory = {
      schema_version: 'ATIF-v1.8',
      session_id: 'sess-xss',
      agent: { name: xss, version: '1.0' },
      notes: xss,
      steps: [
        {
          step_id: 1,
          source: 'agent',
          message: [
            { type: 'text', text: xss },
            { type: 'image', source: { media_type: 'image/png', path: 'javascript:alert(1)' } },
          ],
          reasoning_content: xss,
          tool_calls: [
            {
              tool_call_id: 'tc-xss',
              function_name: xss,
              arguments: { payload: xss },
            },
          ],
          observation: {
            results: [
              {
                source_call_id: 'tc-xss',
                content: xss,
                subagent_trajectory_ref: [{ trajectory_path: 'javascript:alert(1)' }],
              },
            ],
          },
          extra: { hostile: xss },
        },
      ],
    };

    mockSignedAtifFetch(fetchMock, traj, 'identity');

    const el = document.createElement('scion-trajectory-atif-viewer') as ScionTrajectoryAtifViewer;
    container.appendChild(el);
    await el.openSession('agent-1', 'run-1', makeSession({ first_error: xss }));
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('script')).toBeNull();
    expect(el.shadowRoot!.querySelector('img')).toBeNull();
    expect(el.shadowRoot!.querySelector('a[href^="javascript:"]')).toBeNull();
    expect(el.shadowRoot!.textContent).toContain('<script>window.__xss=1</script>');
  });

  it('bounds DOM rendering on 10,500-step trajectories and supports pagination, filtering, and jump', async () => {
    const totalSteps = 10_500;
    const traj: AtifTrajectory = {
      schema_version: 'ATIF-v1.8',
      session_id: 'sess-huge',
      agent: { name: 'claude-code', version: '1.0' },
      steps: Array.from({ length: totalSteps }, (_, idx) => ({
        step_id: idx + 1,
        source: idx % 2 === 0 ? 'user' : 'agent',
        message: idx === 0 ? 'A'.repeat(3_500) : `Step ${idx + 1}`,
      })),
    };

    mockSignedAtifFetch(fetchMock, traj, 'identity');

    const el = document.createElement('scion-trajectory-atif-viewer') as ScionTrajectoryAtifViewer;
    el.pageSize = 50;
    el.maxRenderChars = 200;
    container.appendChild(el);
    await el.openSession('agent-1', 'run-1', makeSession({ step_count: totalSteps }));
    await el.updateComplete;

    // Strictly bounded DOM nodes: 50 steps rendered, not 10,500
    const renderedSteps = el.shadowRoot!.querySelectorAll('[data-testid="atif-step"]');
    expect(renderedSteps.length).toBe(50);
    expect(renderedSteps[0].getAttribute('data-step-id')).toBe('1');
    expect(renderedSteps[49].getAttribute('data-step-id')).toBe('50');

    // Long text is truncated with an expand button
    const expandBtn = renderedSteps[0].querySelector(
      '[data-testid="atif-expand-btn"]'
    ) as HTMLElement;
    expect(expandBtn).not.toBeNull();
    expect(expandBtn.textContent).toContain('Show more');
    expandBtn.click();
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="atif-expand-btn"]')?.textContent).toContain(
      'Show less'
    );

    // Next page renders steps 51..100
    (el.shadowRoot!.querySelector('[data-testid="atif-next-page-btn"]') as HTMLElement).click();
    await el.updateComplete;
    const page2Steps = el.shadowRoot!.querySelectorAll('[data-testid="atif-step"]');
    expect(page2Steps.length).toBe(50);
    expect(page2Steps[0].getAttribute('data-step-id')).toBe('51');

    // Source filter restricts to agent-only steps
    (el.shadowRoot!.querySelector('[data-testid="atif-filter-agent"]') as HTMLElement).click();
    await el.updateComplete;
    const agentSteps = el.shadowRoot!.querySelectorAll('[data-testid="atif-step"]');
    expect(agentSteps.length).toBe(50);
    expect(agentSteps[0].getAttribute('data-step-id')).toBe('2');
  });

  it('ignores bubbled sl-after-hide events from nested sl-details', async () => {
    const traj: AtifTrajectory = {
      schema_version: 'ATIF-v1.8',
      session_id: 'sess-1',
      agent: { name: 'claude-code', version: '1.0' },
      steps: [{ step_id: 1, source: 'agent', message: 'hi', reasoning_content: 'thinking' }],
    };
    mockSignedAtifFetch(fetchMock, traj, 'identity');

    const el = document.createElement('scion-trajectory-atif-viewer') as ScionTrajectoryAtifViewer;
    container.appendChild(el);
    await el.openSession('agent-1', 'run-1', makeSession());
    await el.updateComplete;

    const details = el.shadowRoot!.querySelector('[data-testid="atif-step-reasoning"]')!;
    details.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(el.open).toBe(true);
  });

  it('surfaces 403 and 404 errors cleanly in the viewer', async () => {
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: { message: 'forbidden' } }), {
        status: 403,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const el = document.createElement('scion-trajectory-atif-viewer') as ScionTrajectoryAtifViewer;
    container.appendChild(el);
    await el.openSession('agent-1', 'run-1', makeSession());
    await el.updateComplete;

    const errEl = el.shadowRoot!.querySelector('[data-testid="atif-viewer-error"]');
    expect(errEl?.getAttribute('data-error-kind')).toBe('forbidden');
    expect(errEl?.textContent).toContain('403');
  });

  it('shows a too-large state with Download ATIF when trajectory exceeds step cap', async () => {
    const tinySteps = new Array<string>(50_010).fill('{}').join(',');
    const gz = gzipSync(Buffer.from(`{"steps":[${tinySteps}]}`, 'utf-8'));

    fetchMock
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            agent_id: 'agent-1',
            run_id: 'run-1',
            session_id: 'sess-1',
            parser_version: 'p1',
            inventory_seq: 3,
            atif_schema_version: 'ATIF-v1.8',
            file_format: 'json',
            content_encoding: 'gzip',
            url: '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions/sess-1/content?sig=view',
            method: 'GET',
            expires_at: '2026-12-01T02:00:00Z',
            content_type: 'application/gzip',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      )
      .mockResolvedValueOnce(
        new Response(gz, { status: 200, headers: { 'Content-Type': 'application/gzip' } })
      );

    const el = document.createElement('scion-trajectory-atif-viewer') as ScionTrajectoryAtifViewer;
    container.appendChild(el);
    await el.openSession('agent-1', 'run-1', makeSession());
    await el.updateComplete;

    const tooLargeEl = el.shadowRoot!.querySelector('[data-testid="atif-viewer-too-large"]');
    expect(tooLargeEl).not.toBeNull();
    expect(tooLargeEl?.textContent).toContain('too large to view in the browser');
    expect(
      el.shadowRoot!.querySelector('[data-testid="atif-too-large-download-btn"]')
    ).not.toBeNull();
  });

  it('requests a fresh download URL (without mode=view) on Download ATIF click and surfaces download errors inline', async () => {
    const traj: AtifTrajectory = {
      schema_version: 'ATIF-v1.8',
      session_id: 'sess-1',
      agent: { name: 'claude-code', version: '1.0' },
      steps: [{ step_id: 1, source: 'agent', message: 'Still visible after download error' }],
    };
    mockSignedAtifFetch(fetchMock, traj, 'identity');

    const el = document.createElement('scion-trajectory-atif-viewer') as ScionTrajectoryAtifViewer;
    const triggerSpy = vi
      .spyOn(
        el as unknown as { triggerBrowserDownload: (u: string, f: string) => void },
        'triggerBrowserDownload'
      )
      .mockImplementation(() => {});
    container.appendChild(el);
    await el.openSession('agent-1', 'run-1', makeSession());
    await el.updateComplete;

    // First Download click gets a fresh signed URL (no mode=view)
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          agent_id: 'agent-1',
          run_id: 'run-1',
          session_id: 'sess-1',
          parser_version: 'p1',
          inventory_seq: 3,
          atif_schema_version: 'ATIF-v1.8',
          file_format: 'json',
          content_encoding: 'gzip',
          url: 'https://storage.googleapis.com/bucket/fresh-signed?sig=2',
          method: 'GET',
          expires_at: '2026-12-01T02:10:00Z',
          content_type: 'application/gzip',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const dlBtn = el.shadowRoot!.querySelector(
      '[data-testid="atif-viewer-download-btn"]'
    ) as HTMLElement;
    dlBtn.click();
    await vi.waitFor(() => {
      expect(triggerSpy).toHaveBeenCalledWith(
        'https://storage.googleapis.com/bucket/fresh-signed?sig=2',
        'sess-1.atif.json.gz'
      );
    });
    expect(fetchMock).toHaveBeenNthCalledWith(
      3,
      '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions/sess-1/download?parser_version=p1&inventory_seq=3',
      expect.any(Object)
    );

    // Second Download click failing surfaces inline download error without wiping rendered steps
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: { message: 'signing failed' } }), {
        status: 500,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    dlBtn.click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="atif-viewer-download-error"]')?.textContent
      ).toContain('signing failed');
    });
    expect(el.shadowRoot!.querySelectorAll('[data-testid="atif-step"]').length).toBe(1);
  });

  it('renders ATIF-v2.0 NDJSON with content blocks, colocated actions, compaction, tokens, attribution, and trajectory selector', async () => {
    const ndjson = [
      JSON.stringify({
        type: 'meta',
        meta: { schema_version: 'ATIF-v2.0', document_type: 'trajectories' },
      }),
      JSON.stringify({
        type: 'trajectory',
        session_id: 'sess-v2',
        trajectory_id: 'traj-root',
        trajectory: {
          title: 'Primary Run',
          agent: {
            name: 'claude-code',
            version: '2.1.50',
            model: { name: 'claude-sonnet-4-5' },
          },
          final_metrics: {
            total_steps: 2,
            total_input_tokens: 2000,
            total_cache_read_tokens: 800,
            total_cache_write_tokens: 250,
            total_output_tokens: 400,
            total_reasoning_tokens: 120,
            total_cost_usd: 0.05,
          },
          extensions: {
            'io.scion.trajectory': {
              run_id: 'run-v2',
              parser_version: 'claude-2',
              template: 'developer',
            },
          },
        },
      }),
      JSON.stringify({
        type: 'step',
        session_id: 'sess-v2',
        trajectory_id: 'traj-root',
        step: {
          step_id: 1,
          source: 'agent',
          start_time: '2026-12-01T00:00:02Z',
          compaction: {
            trigger: 'auto',
            tokens_before: 90000,
            tokens_after: 15000,
            summary: 'Summarized earlier context',
          },
          content: [{ type: 'text', text: 'Inspecting repository' }],
          actions: [
            {
              action_id: 'a1',
              name: 'read_file',
              executor: 'environment',
              arguments: { path: 'README.md' },
              errored: true,
              error: { code: 'ENOENT', message: 'file not found' },
              output: [{ type: 'text', text: 'not found' }],
            },
          ],
          metrics: {
            input_tokens: 2000,
            cache_read_tokens: 800,
            cache_write_tokens: 250,
            output_tokens: 400,
            reasoning_tokens: 120,
          },
        },
      }),
      JSON.stringify({
        type: 'trajectory',
        session_id: 'sess-v2',
        trajectory_id: 'traj-sub',
        trajectory: {
          parent_trajectory_id: 'traj-root',
          parent_reason: 'subagent',
          agent: { name: 'sub-worker' },
        },
      }),
      JSON.stringify({
        type: 'step',
        session_id: 'sess-v2',
        trajectory_id: 'traj-sub',
        step: {
          step_id: 1,
          source: 'user',
          content: [{ type: 'text', text: 'Subagent task prompt' }],
        },
      }),
    ].join('\n');

    const gz = gzipSync(Buffer.from(ndjson, 'utf-8'));
    fetchMock
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            agent_id: 'agent-1',
            run_id: 'run-v2',
            session_id: 'sess-v2',
            parser_version: 'claude-2',
            inventory_seq: 1,
            atif_schema_version: 'ATIF-v2.0',
            file_format: 'jsonl',
            content_encoding: 'gzip',
            url: 'https://storage.example/signed-v2?sig=1',
            method: 'GET',
            expires_at: '2026-12-01T02:00:00Z',
            content_type: 'application/gzip',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      )
      .mockResolvedValueOnce(
        new Response(gz, { status: 200, headers: { 'Content-Type': 'application/gzip' } })
      );

    const el = document.createElement('scion-trajectory-atif-viewer') as ScionTrajectoryAtifViewer;
    container.appendChild(el);
    await el.openSession(
      'agent-1',
      'run-v2',
      makeSession({
        session_id: 'sess-v2',
        parser_version: 'claude-2',
        atif_schema_version: 'ATIF-v2.0',
        file_format: 'jsonl',
      })
    );
    await el.updateComplete;

    // Metadata strip: schema, cache_write_tokens, reasoning_tokens, and Scion attribution
    expect(el.shadowRoot!.querySelector('[data-testid="atif-meta-strip"]')?.textContent).toContain(
      'ATIF-v2.0'
    );
    const fmText = el.shadowRoot!.querySelector('[data-testid="atif-final-metrics"]')?.textContent;
    expect(fmText).toContain('250');
    expect(fmText).toContain('120');
    const attrText = el.shadowRoot!.querySelector(
      '[data-testid="atif-scion-attribution"]'
    )?.textContent;
    expect(attrText).toContain('run-v2');
    expect(attrText).toContain('claude-2');

    // Step card: compaction badge, colocated action + error, and metrics
    expect(el.shadowRoot!.querySelector('[data-testid="atif-step-compaction"]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="atif-step-actions"]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="atif-action-error-badge"]')).not.toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-testid="atif-action-error"]')?.textContent
    ).toContain('ENOENT');
    const stepMetrics = el.shadowRoot!.querySelector(
      '[data-testid="atif-step-metrics"]'
    )?.textContent;
    expect(stepMetrics).toContain('250 cache write');
    expect(stepMetrics).toContain('120 reasoning');

    // Multi-trajectory selector switches active trajectory cleanly
    const select = el.shadowRoot!.querySelector(
      '[data-testid="atif-trajectory-select"]'
    ) as HTMLSelectElement;
    expect(select).not.toBeNull();
    expect(select.options.length).toBe(2);
    select.value = 'traj-sub';
    select.dispatchEvent(new Event('change'));
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="atif-step-message"]')?.textContent
    ).toContain('Subagent task prompt');
  });
});
